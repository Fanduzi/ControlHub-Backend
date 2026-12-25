package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

var preflightEmailLikeRE = regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9.\-]+\.[a-z]{2,}`)

// PreflightChangeContext carries scoped read-only change request inputs loaded
// once before the 3-second concurrent check fan-out.
type PreflightChangeContext struct {
	Change              model.ChangeRequest
	LatestPrecheck      *model.ChangeSQLPrecheck
	LatestPlan          *model.ChangeSQLExecutionPlan
	TargetResourceID    *uint64
	TargetDisplayName   *string
	TargetEnvironmentID *uint64
	TargetOwnerID       *uint64
	TargetTeamID        *uint64
	TargetTier          *string
	LatestSavedReportID *uint64
	LatestSavedAt       *time.Time
}

// PreflightDiagSnapshotState carries target diagnostics enablement, endpoint
// drift status, and latest persisted snapshot metrics for runtime_health.
type PreflightDiagSnapshotState struct {
	Configured       bool
	Enabled          bool
	EndpointDrift    bool
	TargetGeneration uint64
	HasSnapshot      bool
	CapturedAt       time.Time
	Status           string
	ActiveSessions   *uint32
	BlockedSessions  *uint32
	MaxTrxAgeSec     *uint32
	ReplicationLagMs *int64
}

// PreflightIncidentSignal carries one open P1/P2 incident signal with live
// AccessScope visibility pre-evaluated (never leaks titles or out-of-scope keys).
type PreflightIncidentSignal struct {
	IncidentKey string
	Severity    string
	Visible     bool
}

// PreflightConflictSignal carries one active/unknown SQL execution conflict
// signal with live AccessScope visibility pre-evaluated.
type PreflightConflictSignal struct {
	ExecutionKey string
	Status       string
	Visible      bool
}

// PreflightRolloutStageContext carries scoped stage targets for rollout pre-flight rollup.
type PreflightRolloutStageContext struct {
	RolloutRunID uint64
	StageOrdinal uint32
	TouchesProd  bool
	Targets      []model.SQLRolloutRunTargetView
}

// PreflightBlastRadiusAnalyzer matches *BlastRadiusService for check #8.
type PreflightBlastRadiusAnalyzer interface {
	Analyze(ctx context.Context, rootID uint64, depth int) (*model.BlastRadiusResponse, error)
}

// ChangePreflightRepository supplies read-only pre-flight queries and immutable
// report persistence.
type ChangePreflightRepository interface {
	LoadPreflightChangeContext(ctx context.Context, changeID uint64) (*PreflightChangeContext, error)
	ListOverlappingGovernanceWindows(ctx context.Context, now time.Time, plannedStart, plannedEnd *time.Time) ([]model.GovernanceWindow, error)
	ListClusterPeerResourceIDs(ctx context.Context, resourceID uint64) ([]uint64, error)
	ListOpenHighSevIncidentsForResources(ctx context.Context, resourceIDs []uint64) ([]PreflightIncidentSignal, error)
	GetLatestDiagnosticStateForPreflight(ctx context.Context, resourceID uint64) (PreflightDiagSnapshotState, error)
	ListActiveExecutionConflictsForResources(ctx context.Context, excludeChangeID uint64, resourceIDs []uint64) ([]PreflightConflictSignal, error)
	ListTableWorkloadSnapshots24h(ctx context.Context, resourceID, targetGen uint64, tables []sqllint.TableRef, defaultDB string, since time.Time) ([]model.DBTableWorkloadSnapshotRow, error)
	ListTeamLeadDisplayNames(ctx context.Context, teamIDs []uint64) (map[uint64][]string, error)
	SavePreflightReportWithAudit(ctx context.Context, actor AuthenticatedUser, actorMachineID *uint64, res model.ChangePreflightResult, now time.Time) (model.ChangePreflightResult, error)
	ListPreflightHistory(ctx context.Context, changeID uint64, limit int) ([]model.ChangePreflightResult, error)
	LoadRolloutStageForPreflight(ctx context.Context, rolloutID uint64, stageOrdinal uint32) (*PreflightRolloutStageContext, error)
}

// ChangePreflightService runs the bounded 3-second concurrent 8-check change
// pre-flight engine, persists immutable snapshots on explicit POST, and
// produces bounded stage rollups for progressive SQL rollouts.
type ChangePreflightService struct {
	repo        ChangePreflightRepository
	blastRadius PreflightBlastRadiusAnalyzer
	clock       Clock
	timeout     time.Duration
}

// NewChangePreflightService constructs a ChangePreflightService with the
// default hard 3-second evaluation timeout.
func NewChangePreflightService(repo ChangePreflightRepository, blastRadius PreflightBlastRadiusAnalyzer, clock Clock) *ChangePreflightService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &ChangePreflightService{
		repo:        repo,
		blastRadius: blastRadius,
		clock:       clock,
		timeout:     model.DefaultPreflightBudget,
	}
}

// WithTimeout overrides the concurrent evaluation timeout (intended for fast unit tests).
func (s *ChangePreflightService) WithTimeout(d time.Duration) *ChangePreflightService {
	if s != nil && d > 0 {
		s.timeout = d
	}
	return s
}

// Evaluate runs a strictly read-only 3-second concurrent 8-check Pre-Flight
// evaluation for changeID (zero DB writes, live AccessScope, prod MFA fail-closed).
func (s *ChangePreflightService) Evaluate(ctx context.Context, changeID uint64) (model.ChangePreflightResult, error) {
	if changeID == 0 {
		return model.ChangePreflightResult{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	pctx, err := s.loadAndAuthorizeChangeContext(ctx, changeID)
	if err != nil {
		return model.ChangePreflightResult{}, err
	}
	return s.evaluateContext(ctx, pctx), nil
}

// EvaluateAndPersist runs the 3-second Pre-Flight evaluation and persists an
// immutable snapshot in change_preflight_reports with a change.preflight_checked audit.
func (s *ChangePreflightService) EvaluateAndPersist(ctx context.Context, actor AuthenticatedUser, changeID uint64) (model.ChangePreflightResult, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangePreflightResult{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangePreflightResult{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	pctx, err := s.loadAndAuthorizeChangeContext(ctx, changeID)
	if err != nil {
		return model.ChangePreflightResult{}, err
	}
	res := s.evaluateContext(ctx, pctx)
	var actorMachineID *uint64
	if pc, ok := PersonalMachineCallerFromContext(ctx); ok && pc.MachinePrincipalID > 0 {
		id := pc.MachinePrincipalID
		actorMachineID = &id
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	saved, err := s.repo.SavePreflightReportWithAudit(ctx, actor, actorMachineID, res, now)
	if err != nil {
		return model.ChangePreflightResult{}, err
	}
	return saved, nil
}

// History returns recent persisted Pre-Flight snapshots for changeID (limit 1..20, default 10).
func (s *ChangePreflightService) History(ctx context.Context, changeID uint64, limit int) (model.ChangePreflightHistoryResponse, error) {
	if changeID == 0 {
		return model.ChangePreflightHistoryResponse{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if limit == 0 {
		limit = model.DefaultPreflightHistoryLimit
	}
	if limit < 1 || limit > model.MaxPreflightHistoryLimit {
		return model.ChangePreflightHistoryResponse{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrValidationFailed, model.MaxPreflightHistoryLimit)
	}
	if _, err := s.loadAndAuthorizeChangeContext(ctx, changeID); err != nil {
		return model.ChangePreflightHistoryResponse{}, err
	}
	items, err := s.repo.ListPreflightHistory(ctx, changeID, limit)
	if err != nil {
		return model.ChangePreflightHistoryResponse{}, err
	}
	if items == nil {
		items = []model.ChangePreflightResult{}
	}
	return model.ChangePreflightHistoryResponse{Items: items}, nil
}

// EvaluateRolloutStage runs a bounded 3-second concurrent Pre-Flight rollup
// across all child change requests in one progressive SQL rollout stage.
func (s *ChangePreflightService) EvaluateRolloutStage(ctx context.Context, rolloutID uint64, stageOrdinal uint32) (model.SQLRolloutStagePreflightResponse, error) {
	if rolloutID == 0 {
		return model.SQLRolloutStagePreflightResponse{}, fmt.Errorf("%w: rollout id must be positive", ErrValidationFailed)
	}
	if stageOrdinal == 0 {
		return model.SQLRolloutStagePreflightResponse{}, fmt.Errorf("%w: stageOrdinal must be positive", ErrValidationFailed)
	}
	stageCtx, err := s.repo.LoadRolloutStageForPreflight(ctx, rolloutID, stageOrdinal)
	if err != nil {
		return model.SQLRolloutStagePreflightResponse{}, err
	}
	if stageCtx.TouchesProd {
		prodTier := model.EnvironmentTierProduction
		if err := RequireMFAForProductionTier(ctx, &prodTier); err != nil {
			return model.SQLRolloutStagePreflightResponse{}, err
		}
	}

	startWall := time.Now()
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	budget := s.timeout
	if budget <= 0 {
		budget = model.DefaultPreflightBudget
	}
	evalCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	targets := make([]model.SQLRolloutStagePreflightTargetItem, len(stageCtx.Targets))
	type targetRes struct {
		idx  int
		item model.SQLRolloutStagePreflightTargetItem
	}
	resCh := make(chan targetRes, len(stageCtx.Targets))
	sem := make(chan struct{}, 8)

	for i, t := range stageCtx.Targets {
		idx, tgt := i, t
		go func() {
			defer func() {
				if r := recover(); r != nil {
					resCh <- targetRes{
						idx: idx,
						item: model.SQLRolloutStagePreflightTargetItem{
							TargetOrdinal:     tgt.TargetOrdinal,
							TargetResourceID:  tgt.TargetResourceID,
							TargetDisplayName: tgt.TargetDisplayName,
							DatabaseName:      tgt.DatabaseName,
							ChangeRequestID:   tgt.ChangeRequestID,
							ChangeKey:         tgt.ChangeKey,
							Verdict:           model.PreflightStatusGray,
							UnknownCount:      8,
							TimedOut:          true,
							TopDetailCodes:    []string{"check_panic"},
						},
					}
				}
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-evalCtx.Done():
				resCh <- targetRes{
					idx: idx,
					item: model.SQLRolloutStagePreflightTargetItem{
						TargetOrdinal:     tgt.TargetOrdinal,
						TargetResourceID:  tgt.TargetResourceID,
						TargetDisplayName: tgt.TargetDisplayName,
						DatabaseName:      tgt.DatabaseName,
						ChangeRequestID:   tgt.ChangeRequestID,
						ChangeKey:         tgt.ChangeKey,
						Verdict:           model.PreflightStatusGray,
						UnknownCount:      8,
						TimedOut:          true,
						TopDetailCodes:    []string{"check_timeout"},
					},
				}
				return
			}
			pctx, pErr := s.repo.LoadPreflightChangeContext(evalCtx, tgt.ChangeRequestID)
			if pErr != nil {
				code := "target_eval_unavailable"
				timedOut := errors.Is(pErr, context.DeadlineExceeded) || evalCtx.Err() != nil
				if timedOut {
					code = "check_timeout"
				}
				resCh <- targetRes{
					idx: idx,
					item: model.SQLRolloutStagePreflightTargetItem{
						TargetOrdinal:     tgt.TargetOrdinal,
						TargetResourceID:  tgt.TargetResourceID,
						TargetDisplayName: tgt.TargetDisplayName,
						DatabaseName:      tgt.DatabaseName,
						ChangeRequestID:   tgt.ChangeRequestID,
						ChangeKey:         tgt.ChangeKey,
						Verdict:           model.PreflightStatusGray,
						UnknownCount:      8,
						TimedOut:          timedOut,
						TopDetailCodes:    []string{code},
					},
				}
				return
			}
			eval := s.evaluateContext(evalCtx, pctx)
			topCodes := make([]string, 0, 3)
			for _, ck := range eval.Checks {
				if ck.Status == model.PreflightStatusRed || ck.Status == model.PreflightStatusYellow || ck.Status == model.PreflightStatusGray {
					topCodes = append(topCodes, ck.DetailCode)
					if len(topCodes) >= 3 {
						break
					}
				}
			}
			resCh <- targetRes{
				idx: idx,
				item: model.SQLRolloutStagePreflightTargetItem{
					TargetOrdinal:     tgt.TargetOrdinal,
					TargetResourceID:  tgt.TargetResourceID,
					TargetDisplayName: tgt.TargetDisplayName,
					DatabaseName:      tgt.DatabaseName,
					ChangeRequestID:   tgt.ChangeRequestID,
					ChangeKey:         tgt.ChangeKey,
					Verdict:           eval.Verdict,
					HardBlockCount:    eval.HardBlockCount,
					WarningCount:      eval.WarningCount,
					UnknownCount:      eval.UnknownCount,
					TimedOut:          eval.TimedOut,
					TopDetailCodes:    topCodes,
				},
			}
		}()
	}

	filled := make([]bool, len(stageCtx.Targets))
	collected := 0
	anyTimedOut := false
collectLoop:
	for collected < len(stageCtx.Targets) {
		select {
		case tr := <-resCh:
			if !filled[tr.idx] {
				targets[tr.idx] = tr.item
				filled[tr.idx] = true
				collected++
				if tr.item.TimedOut {
					anyTimedOut = true
				}
			}
		case <-evalCtx.Done():
			anyTimedOut = true
			break collectLoop
		}
	}
	for i, tgt := range stageCtx.Targets {
		if !filled[i] {
			targets[i] = model.SQLRolloutStagePreflightTargetItem{
				TargetOrdinal:     tgt.TargetOrdinal,
				TargetResourceID:  tgt.TargetResourceID,
				TargetDisplayName: tgt.TargetDisplayName,
				DatabaseName:      tgt.DatabaseName,
				ChangeRequestID:   tgt.ChangeRequestID,
				ChangeKey:         tgt.ChangeKey,
				Verdict:           model.PreflightStatusGray,
				UnknownCount:      8,
				TimedOut:          true,
				TopDetailCodes:    []string{"check_timeout"},
			}
		}
		if targets[i].TopDetailCodes == nil {
			targets[i].TopDetailCodes = []string{}
		}
	}

	totalHard, totalWarn, totalUnknown := 0, 0, 0
	for _, t := range targets {
		totalHard += t.HardBlockCount
		totalWarn += t.WarningCount
		totalUnknown += t.UnknownCount
	}
	verdict := model.PreflightStatusGreen
	switch {
	case totalHard > 0:
		verdict = model.PreflightStatusRed
	case totalWarn > 0:
		verdict = model.PreflightStatusYellow
	case totalUnknown > 0 || len(targets) == 0:
		verdict = model.PreflightStatusGray
	}
	return model.SQLRolloutStagePreflightResponse{
		RolloutRunID:   rolloutID,
		StageOrdinal:   stageOrdinal,
		Verdict:        verdict,
		HardBlockCount: totalHard,
		WarningCount:   totalWarn,
		UnknownCount:   totalUnknown,
		DurationMs:     time.Since(startWall).Milliseconds(),
		TimedOut:       anyTimedOut,
		EvaluatedAt:    now,
		Targets:        targets,
	}, nil
}

func (s *ChangePreflightService) loadAndAuthorizeChangeContext(ctx context.Context, changeID uint64) (*PreflightChangeContext, error) {
	pctx, err := s.repo.LoadPreflightChangeContext(ctx, changeID)
	if err != nil {
		return nil, err
	}
	if err := RequirePersonalMFAForProductionTier(ctx, pctx.Change.EnvironmentTier); err != nil {
		return nil, err
	}
	if pctx.TargetTier != nil {
		if err := RequirePersonalMFAForProductionTier(ctx, pctx.TargetTier); err != nil {
			return nil, err
		}
	}
	if !IsPersonalMachineContext(ctx) {
		if err := RequireMFAForProductionTier(ctx, pctx.Change.EnvironmentTier); err != nil {
			return nil, err
		}
		if pctx.TargetTier != nil {
			if err := RequireMFAForProductionTier(ctx, pctx.TargetTier); err != nil {
				return nil, err
			}
		}
	}
	return pctx, nil
}

type preflightCheckOutcome struct {
	idx                     int
	item                    model.ChangePreflightCheckItem
	timedOut                bool
	affectedOwners          []model.ChangePreflightAffectedOwner
	impactedServiceNames    []string
	restrictedImpactedCount int
}

func (s *ChangePreflightService) evaluateContext(parentCtx context.Context, pctx *PreflightChangeContext) model.ChangePreflightResult {
	startWall := time.Now()
	now := s.clock.Now().UTC().Truncate(time.Microsecond)

	budget := s.timeout
	if budget <= 0 {
		budget = model.DefaultPreflightBudget
	}
	evalCtx, cancel := context.WithTimeout(parentCtx, budget)
	defer cancel()

	// Memoize shared read-only lookups used by multiple checks (cluster peers & diag state).
	var (
		peersOnce sync.Once
		peersIDs  []uint64
		peersErr  error
		diagOnce  sync.Once
		diagState PreflightDiagSnapshotState
		diagErr   error
	)
	getClusterIDs := func(ctx context.Context) ([]uint64, error) {
		if pctx.TargetResourceID == nil || *pctx.TargetResourceID == 0 {
			return nil, nil
		}
		peersOnce.Do(func() {
			base := *pctx.TargetResourceID
			peers, err := s.repo.ListClusterPeerResourceIDs(ctx, base)
			if err != nil {
				peersErr = err
				return
			}
			seen := map[uint64]struct{}{base: {}}
			out := []uint64{base}
			for _, id := range peers {
				if id == 0 {
					continue
				}
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					out = append(out, id)
				}
			}
			peersIDs = out
		})
		return peersIDs, peersErr
	}
	getDiagState := func(ctx context.Context) (PreflightDiagSnapshotState, error) {
		if pctx.TargetResourceID == nil || *pctx.TargetResourceID == 0 {
			return PreflightDiagSnapshotState{}, nil
		}
		diagOnce.Do(func() {
			diagState, diagErr = s.repo.GetLatestDiagnosticStateForPreflight(ctx, *pctx.TargetResourceID)
		})
		return diagState, diagErr
	}

	keys := model.CanonicalPreflightCheckKeys()
	outCh := make(chan preflightCheckOutcome, len(keys))

	runCheck := func(idx int, key string, fn func(context.Context) preflightCheckOutcome) {
		go func() {
			ckStart := time.Now()
			defer func() {
				if r := recover(); r != nil {
					outCh <- preflightCheckOutcome{
						idx: idx,
						item: model.ChangePreflightCheckItem{
							CheckKey:   key,
							Status:     model.PreflightStatusGray,
							Severity:   model.PreflightSeverityUnknown,
							DurationMs: time.Since(ckStart).Milliseconds(),
							Summary:    "Pre-flight check failed unexpectedly; signal unavailable.",
							DetailCode: "check_panic",
							Metrics:    map[string]any{},
						},
					}
				}
			}()
			out := fn(evalCtx)
			out.idx = idx
			out.item.CheckKey = key
			out.item.DurationMs = time.Since(ckStart).Milliseconds()
			if out.item.Metrics == nil {
				out.item.Metrics = map[string]any{}
			}
			outCh <- out
		}()
	}

	runCheck(0, model.PreflightCheckSQLStaticAudit, func(ctx context.Context) preflightCheckOutcome {
		return preflightCheckOutcome{item: evaluateSQLStaticAuditCheck(pctx)}
	})
	runCheck(1, model.PreflightCheckReadonlyImpact, func(ctx context.Context) preflightCheckOutcome {
		return preflightCheckOutcome{item: evaluateReadonlyImpactCheck(pctx)}
	})
	runCheck(2, model.PreflightCheckGovernanceWindows, func(ctx context.Context) preflightCheckOutcome {
		return s.evaluateGovernanceWindowsCheck(ctx, pctx, now)
	})
	runCheck(3, model.PreflightCheckActiveIncidents, func(ctx context.Context) preflightCheckOutcome {
		return s.evaluateActiveIncidentsCheck(ctx, pctx, getClusterIDs)
	})
	runCheck(4, model.PreflightCheckRuntimeHealth, func(ctx context.Context) preflightCheckOutcome {
		return s.evaluateRuntimeHealthCheck(ctx, pctx, now, getDiagState)
	})
	runCheck(5, model.PreflightCheckClusterConflicts, func(ctx context.Context) preflightCheckOutcome {
		return s.evaluateClusterConflictsCheck(ctx, pctx, getClusterIDs)
	})
	runCheck(6, model.PreflightCheckTableWritePeak, func(ctx context.Context) preflightCheckOutcome {
		return s.evaluateTableWritePeakCheck(ctx, pctx, now, getDiagState)
	})
	runCheck(7, model.PreflightCheckBlastRadius, func(ctx context.Context) preflightCheckOutcome {
		return s.evaluateBlastRadiusCheck(ctx, pctx)
	})

	checks := make([]model.ChangePreflightCheckItem, len(keys))
	filled := make([]bool, len(keys))
	collected := 0
	anyTimedOut := false
	var (
		affectedOwners          []model.ChangePreflightAffectedOwner
		impactedServiceNames    []string
		restrictedImpactedCount int
	)

waitLoop:
	for collected < len(keys) {
		select {
		case res := <-outCh:
			if !filled[res.idx] {
				checks[res.idx] = res.item
				filled[res.idx] = true
				collected++
				if res.timedOut {
					anyTimedOut = true
				}
				if res.idx == 7 {
					affectedOwners = res.affectedOwners
					impactedServiceNames = res.impactedServiceNames
					restrictedImpactedCount = res.restrictedImpactedCount
				}
			}
		case <-evalCtx.Done():
			anyTimedOut = true
			break waitLoop
		}
	}

	elapsedMs := time.Since(startWall).Milliseconds()
	for i, key := range keys {
		if !filled[i] {
			checks[i] = model.ChangePreflightCheckItem{
				CheckKey:   key,
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				DurationMs: elapsedMs,
				Summary:    "Check exceeded the 3-second pre-flight budget.",
				DetailCode: "check_timeout",
				Metrics:    map[string]any{"timeoutMs": budget.Milliseconds()},
			}
		}
	}
	if affectedOwners == nil {
		affectedOwners = []model.ChangePreflightAffectedOwner{}
	}

	verdict, hardBlocks, warnings, unknowns := model.ComputePreflightVerdict(checks)

	var precheckID, planID *uint64
	if pctx.LatestPrecheck != nil && pctx.LatestPrecheck.ID > 0 {
		id := pctx.LatestPrecheck.ID
		precheckID = &id
	}
	if pctx.LatestPlan != nil && pctx.LatestPlan.ID > 0 {
		id := pctx.LatestPlan.ID
		planID = &id
	}

	draft := buildPreflightNotificationDraft(pctx, verdict, hardBlocks, warnings, unknowns, affectedOwners, impactedServiceNames, restrictedImpactedCount)

	return model.ChangePreflightResult{
		ChangeRequestID:         pctx.Change.ID,
		ChangeKey:               pctx.Change.ChangeKey,
		ChangeSpecSHA256:        pctx.Change.SpecSHA256,
		PrecheckID:              precheckID,
		PlanID:                  planID,
		TargetResourceID:        pctx.TargetResourceID,
		TargetDisplayName:       pctx.TargetDisplayName,
		Verdict:                 verdict,
		HardBlockCount:          hardBlocks,
		WarningCount:            warnings,
		UnknownCount:            unknowns,
		DurationMs:              elapsedMs,
		TimedOut:                anyTimedOut,
		EvaluatedAt:             now,
		Checks:                  checks,
		AffectedOwners:          affectedOwners,
		RestrictedImpactedCount: restrictedImpactedCount,
		NotificationDraft:       draft,
		LatestSavedReportID:     pctx.LatestSavedReportID,
		LatestSavedAt:           pctx.LatestSavedAt,
	}
}

func isSQLChangeForPreflight(cr model.ChangeRequest, precheck *model.ChangeSQLPrecheck) bool {
	return cr.ChangeType == model.ChangeTypeDatabaseDDL ||
		cr.ChangeType == model.ChangeTypeDatabaseDML ||
		cr.ExecutionKind == model.ChangeExecutionKindManagedSQL ||
		precheck != nil
}

func evaluateSQLStaticAuditCheck(pctx *PreflightChangeContext) model.ChangePreflightCheckItem {
	href := fmt.Sprintf("/changes/%d", pctx.Change.ID)
	if !isSQLChangeForPreflight(pctx.Change, pctx.LatestPrecheck) {
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "Non-SQL manual change; static SQL audit is not applicable.",
			DetailCode: "not_applicable",
			Metrics:    map[string]any{"changeType": pctx.Change.ChangeType},
			Href:       &href,
		}
	}
	if pctx.LatestPrecheck == nil {
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusRed,
			Severity:   model.PreflightSeverityHardBlock,
			Summary:    "SQL change has no attached SQL static audit precheck.",
			DetailCode: "precheck_missing",
			Metrics:    map[string]any{"hasPrecheck": false},
			Href:       &href,
		}
	}
	if pctx.LatestPrecheck.ChangeSpecSHA256 != "" && pctx.LatestPrecheck.ChangeSpecSHA256 != pctx.Change.SpecSHA256 {
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusRed,
			Severity:   model.PreflightSeverityHardBlock,
			Summary:    "Latest SQL precheck does not match current change specification hash.",
			DetailCode: "precheck_stale",
			Metrics:    map[string]any{"precheckId": pctx.LatestPrecheck.ID, "specMatches": false},
			Href:       &href,
		}
	}
	critCount, highCount, medCount := 0, 0, 0
	for _, f := range pctx.LatestPrecheck.Findings {
		switch strings.ToLower(strings.TrimSpace(f.Severity)) {
		case "critical":
			critCount++
		case "high":
			highCount++
		case "medium":
			medCount++
		}
	}
	metrics := map[string]any{
		"precheckId":     pctx.LatestPrecheck.ID,
		"riskLevel":      pctx.LatestPrecheck.RiskLevel,
		"statementCount": pctx.LatestPrecheck.StatementCount,
		"findingCount":   len(pctx.LatestPrecheck.Findings),
		"criticalCount":  critCount,
		"highCount":      highCount,
		"mediumCount":    medCount,
	}
	externalReject := pctx.LatestPlan != nil && pctx.LatestPlan.ExternalAudit != nil && pctx.LatestPlan.ExternalAudit.Verdict == "reject"
	if pctx.LatestPrecheck.HasCriticalFindings || critCount > 0 || externalReject {
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusRed,
			Severity:   model.PreflightSeverityHardBlock,
			Summary:    "Critical SQL audit findings or external policy rejection detected.",
			DetailCode: "critical_sql_findings",
			Metrics:    metrics,
			Href:       &href,
		}
	}
	if highCount > 0 || medCount > 0 {
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusYellow,
			Severity:   model.PreflightSeverityWarning,
			Summary:    fmt.Sprintf("SQL audit reported %d high and %d medium severity findings.", highCount, medCount),
			DetailCode: "sql_findings_warning",
			Metrics:    metrics,
			Href:       &href,
		}
	}
	return model.ChangePreflightCheckItem{
		Status:     model.PreflightStatusGreen,
		Severity:   model.PreflightSeverityInfo,
		Summary:    "SQL static audit passed with zero critical or warning findings.",
		DetailCode: "clean",
		Metrics:    metrics,
		Href:       &href,
	}
}

func evaluateReadonlyImpactCheck(pctx *PreflightChangeContext) model.ChangePreflightCheckItem {
	href := fmt.Sprintf("/changes/%d", pctx.Change.ID)
	if !isSQLChangeForPreflight(pctx.Change, pctx.LatestPrecheck) {
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "Non-SQL manual change; read-only impact check is not applicable.",
			DetailCode: "not_applicable",
			Metrics:    map[string]any{"changeType": pctx.Change.ChangeType},
			Href:       &href,
		}
	}
	if pctx.LatestPrecheck == nil {
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGray,
			Severity:   model.PreflightSeverityUnknown,
			Summary:    "Read-only impact cannot be evaluated without an attached SQL precheck.",
			DetailCode: "precheck_missing",
			Metrics:    map[string]any{"hasPrecheck": false},
			Href:       &href,
		}
	}
	switch pctx.LatestPrecheck.LiveCheckStatus {
	case model.LiveCheckStatusNotRequested:
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGray,
			Severity:   model.PreflightSeverityUnknown,
			Summary:    "Live read-only impact inspection was not requested on this precheck.",
			DetailCode: "live_impact_not_requested",
			Metrics:    map[string]any{"liveCheckStatus": pctx.LatestPrecheck.LiveCheckStatus},
			Href:       &href,
		}
	case model.LiveCheckStatusSkippedUnsupported:
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGray,
			Severity:   model.PreflightSeverityUnknown,
			Summary:    "Live read-only impact inspection is unsupported for this target or SQL shape.",
			DetailCode: "live_impact_unsupported",
			Metrics:    map[string]any{"liveCheckStatus": pctx.LatestPrecheck.LiveCheckStatus},
			Href:       &href,
		}
	case model.LiveCheckStatusFailedTarget:
		m := map[string]any{"liveCheckStatus": pctx.LatestPrecheck.LiveCheckStatus}
		if pctx.LatestPrecheck.Impact != nil && pctx.LatestPrecheck.Impact.FailureCode != "" {
			m["failureCode"] = pctx.LatestPrecheck.Impact.FailureCode
		}
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGray,
			Severity:   model.PreflightSeverityUnknown,
			Summary:    "Live read-only impact inspection failed against the target database.",
			DetailCode: "live_impact_failed",
			Metrics:    m,
			Href:       &href,
		}
	case model.LiveCheckStatusSucceeded:
		if pctx.LatestPrecheck.Impact == nil {
			return model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Read-only impact details are absent on the precheck record.",
				DetailCode: "live_impact_missing",
				Metrics:    map[string]any{"liveCheckStatus": pctx.LatestPrecheck.LiveCheckStatus},
				Href:       &href,
			}
		}
		var maxTableRows int64
		var maxExplainRows uint64
		fullScans := 0
		for _, t := range pctx.LatestPrecheck.Impact.Tables {
			if t.EstimatedRows > maxTableRows {
				maxTableRows = t.EstimatedRows
			}
		}
		for _, ex := range pctx.LatestPrecheck.Impact.Explains {
			if ex.FullTableScan {
				fullScans++
			}
			if ex.EstimatedRows != nil && *ex.EstimatedRows > maxExplainRows {
				maxExplainRows = *ex.EstimatedRows
			}
		}
		rowLimit := uint64(model.DefaultDBExecMaxDMLRows)
		if pctx.LatestPlan != nil && pctx.LatestPlan.Bounds.MaxAffectedRows > 0 {
			rowLimit = uint64(pctx.LatestPlan.Bounds.MaxAffectedRows)
		}
		metrics := map[string]any{
			"liveCheckStatus":    pctx.LatestPrecheck.LiveCheckStatus,
			"tableCount":         len(pctx.LatestPrecheck.Impact.Tables),
			"maxTableRows":       maxTableRows,
			"maxExplainRows":     maxExplainRows,
			"fullTableScanCount": fullScans,
			"rowBound":           rowLimit,
		}
		if fullScans > 0 || maxExplainRows >= rowLimit || maxTableRows >= 1_000_000 {
			return model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusYellow,
				Severity:   model.PreflightSeverityWarning,
				Summary:    "Read-only impact indicates elevated row scope or full table scan.",
				DetailCode: "elevated_row_impact",
				Metrics:    metrics,
				Href:       &href,
			}
		}
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "Read-only target impact inspection succeeded within safe bounds.",
			DetailCode: "impact_within_bounds",
			Metrics:    metrics,
			Href:       &href,
		}
	default:
		return model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGray,
			Severity:   model.PreflightSeverityUnknown,
			Summary:    "Read-only impact status is unknown.",
			DetailCode: "live_impact_unknown",
			Metrics:    map[string]any{"liveCheckStatus": pctx.LatestPrecheck.LiveCheckStatus},
			Href:       &href,
		}
	}
}

func (s *ChangePreflightService) evaluateGovernanceWindowsCheck(ctx context.Context, pctx *PreflightChangeContext, now time.Time) preflightCheckOutcome {
	href := "/governance-windows"
	windows, err := s.repo.ListOverlappingGovernanceWindows(ctx, now, pctx.Change.PlannedStartAt, pctx.Change.PlannedEndAt)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	changeScope := pctx.Change.Scope()
	var targetScope *model.ScopeTuple
	if pctx.TargetResourceID != nil {
		ts := model.ScopeTuple{
			EnvironmentID: pctx.TargetEnvironmentID,
			OwnerID:       pctx.TargetOwnerID,
			TeamID:        pctx.TargetTeamID,
			ResourceID:    pctx.TargetResourceID,
		}
		targetScope = &ts
	}
	matchesScope := func(w model.GovernanceWindow) bool {
		if model.FreezeBlocksScope(w.Scope(), changeScope) {
			return true
		}
		if targetScope != nil && model.FreezeBlocksScope(w.Scope(), *targetScope) {
			return true
		}
		return false
	}

	freezeCount := 0
	activeNowFreezes := 0
	plannedFreezes := 0
	allAllowOverride := true
	maintCount := 0

	for _, w := range windows {
		if !matchesScope(w) {
			continue
		}
		overlapsNow := !now.Before(w.StartsAt) && now.Before(w.EndsAt)
		overlapsPlanned := windowOverlapsPlanned(w, pctx.Change.PlannedStartAt, pctx.Change.PlannedEndAt)
		if !overlapsNow && !overlapsPlanned {
			continue
		}
		switch w.WindowKind {
		case model.GovernanceWindowKindChangeFreeze:
			freezeCount++
			if overlapsNow {
				activeNowFreezes++
			}
			if overlapsPlanned {
				plannedFreezes++
			}
			if !w.AllowEmergencyOverride {
				allAllowOverride = false
			}
		case model.GovernanceWindowKindMaintenance:
			maintCount++
		}
	}

	metrics := map[string]any{
		"blockingFreezeCount":    freezeCount,
		"activeNowFreezeCount":   activeNowFreezes,
		"plannedOverlapCount":    plannedFreezes,
		"inMaintenanceWindow":    maintCount > 0,
		"maintenanceWindowCount": maintCount,
	}
	if freezeCount > 0 {
		metrics["allowEmergencyOverride"] = allAllowOverride
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusRed,
				Severity:   model.PreflightSeverityHardBlock,
				Summary:    fmt.Sprintf("%d active or planned change freeze window(s) block this change.", freezeCount),
				DetailCode: "change_freeze_active",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	if maintCount > 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGreen,
				Severity:   model.PreflightSeverityInfo,
				Summary:    "Change falls within an active or planned maintenance window with no blocking freezes.",
				DetailCode: "in_maintenance_window",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	return preflightCheckOutcome{
		item: model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "No active or planned change freeze windows block this change.",
			DetailCode: "no_blocking_freeze",
			Metrics:    metrics,
			Href:       &href,
		},
	}
}

func windowOverlapsPlanned(w model.GovernanceWindow, plannedStart, plannedEnd *time.Time) bool {
	if plannedStart == nil && plannedEnd == nil {
		return false
	}
	if plannedStart != nil && plannedEnd != nil {
		return w.StartsAt.Before(*plannedEnd) && plannedStart.Before(w.EndsAt)
	}
	if plannedStart != nil {
		return !plannedStart.Before(w.StartsAt) && plannedStart.Before(w.EndsAt)
	}
	return !plannedEnd.Before(w.StartsAt) && plannedEnd.Before(w.EndsAt)
}

func (s *ChangePreflightService) evaluateActiveIncidentsCheck(
	ctx context.Context,
	pctx *PreflightChangeContext,
	getClusterIDs func(context.Context) ([]uint64, error),
) preflightCheckOutcome {
	href := "/incidents"
	if pctx.TargetResourceID == nil || *pctx.TargetResourceID == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Change has no target resource bound; active incident check skipped.",
				DetailCode: "no_target_resource",
				Metrics:    map[string]any{},
				Href:       &href,
			},
		}
	}
	clusterIDs, err := getClusterIDs(ctx)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	signals, err := s.repo.ListOpenHighSevIncidentsForResources(ctx, clusterIDs)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	p1Count, p2Count, restrictedCount := 0, 0, 0
	visibleKeys := make([]string, 0)
	for _, sig := range signals {
		switch strings.ToLower(strings.TrimSpace(sig.Severity)) {
		case model.IncidentSeverityP1:
			p1Count++
		case model.IncidentSeverityP2:
			p2Count++
		default:
			continue
		}
		if sig.Visible && sig.IncidentKey != "" {
			if len(visibleKeys) < 10 {
				visibleKeys = append(visibleKeys, sig.IncidentKey)
			}
		} else {
			restrictedCount++
		}
	}
	metrics := map[string]any{
		"p1Count":                 p1Count,
		"p2Count":                 p2Count,
		"clusterResourceCount":    len(clusterIDs),
		"visibleIncidentKeys":     visibleKeys,
		"restrictedIncidentCount": restrictedCount,
	}
	if p1Count > 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusRed,
				Severity:   model.PreflightSeverityHardBlock,
				Summary:    fmt.Sprintf("%d open P1 incident(s) active on target or cluster peers.", p1Count),
				DetailCode: "active_p1_incident",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	if p2Count > 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusYellow,
				Severity:   model.PreflightSeverityWarning,
				Summary:    fmt.Sprintf("%d open P2 incident(s) active on target or cluster peers.", p2Count),
				DetailCode: "active_p2_incident",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	return preflightCheckOutcome{
		item: model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "No open P1 or P2 incidents detected on target or cluster peers.",
			DetailCode: "no_active_incidents",
			Metrics:    metrics,
			Href:       &href,
		},
	}
}

func (s *ChangePreflightService) evaluateRuntimeHealthCheck(
	ctx context.Context,
	pctx *PreflightChangeContext,
	now time.Time,
	getDiagState func(context.Context) (PreflightDiagSnapshotState, error),
) preflightCheckOutcome {
	if pctx.TargetResourceID == nil || *pctx.TargetResourceID == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Change has no target resource bound; runtime health is unknown.",
				DetailCode: "no_target_resource",
				Metrics:    map[string]any{},
			},
		}
	}
	href := fmt.Sprintf("/databases/%d/diagnostics", *pctx.TargetResourceID)
	st, err := getDiagState(ctx)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	if !st.Configured {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Target database diagnostics binding is not configured.",
				DetailCode: "diagnostics_unconfigured",
				Metrics:    map[string]any{"configured": false},
				Href:       &href,
			},
		}
	}
	if !st.Enabled {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Target database diagnostics collection is disabled.",
				DetailCode: "diagnostics_disabled",
				Metrics:    map[string]any{"configured": true, "enabled": false},
				Href:       &href,
			},
		}
	}
	if st.EndpointDrift {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Diagnostic target endpoint drifted from live CMDB profile.",
				DetailCode: "diagnostics_target_drift",
				Metrics:    map[string]any{"endpointDrift": true},
				Href:       &href,
			},
		}
	}
	if !st.HasSnapshot {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "No persisted runtime diagnostic snapshot available for current target generation.",
				DetailCode: "diagnostics_no_snapshot",
				Metrics:    map[string]any{"hasSnapshot": false},
				Href:       &href,
			},
		}
	}
	age := now.Sub(st.CapturedAt.UTC())
	if age < 0 {
		age = 0
	}
	ageSec := int64(age / time.Second)
	metrics := map[string]any{
		"snapshotStatus": st.Status,
		"snapshotAgeSec": ageSec,
	}
	if st.ReplicationLagMs != nil {
		metrics["replicationLagMs"] = *st.ReplicationLagMs
	}
	if st.BlockedSessions != nil {
		metrics["blockedSessions"] = *st.BlockedSessions
	}
	if st.MaxTrxAgeSec != nil {
		metrics["maxTrxAgeSec"] = *st.MaxTrxAgeSec
	}
	if st.ActiveSessions != nil {
		metrics["activeSessions"] = *st.ActiveSessions
	}
	if age > model.PreflightSnapshotMaxFreshness {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Latest runtime diagnostic snapshot is older than 30 minutes.",
				DetailCode: "diagnostics_snapshot_stale",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	if st.Status == model.DBDiagStatusUnreachable {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Target database was unreachable during the latest diagnostic capture.",
				DetailCode: "diagnostics_target_unreachable",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	if st.Status == model.DBDiagStatusCritical ||
		(st.ReplicationLagMs != nil && *st.ReplicationLagMs >= 5000) ||
		(st.BlockedSessions != nil && *st.BlockedSessions >= 5) {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusRed,
				Severity:   model.PreflightSeverityHardBlock,
				Summary:    "Target database exhibits critical runtime degradation, lag, or lock blocking.",
				DetailCode: "runtime_degraded_critical",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	if st.Status == model.DBDiagStatusWarning ||
		(st.ReplicationLagMs != nil && *st.ReplicationLagMs >= 1000) ||
		(st.BlockedSessions != nil && *st.BlockedSessions > 0) ||
		(st.MaxTrxAgeSec != nil && *st.MaxTrxAgeSec >= 60) {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusYellow,
				Severity:   model.PreflightSeverityWarning,
				Summary:    "Target database shows elevated replication lag, blocked sessions, or long transactions.",
				DetailCode: "runtime_degraded_warning",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	return preflightCheckOutcome{
		item: model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "Fresh runtime diagnostic snapshot reports healthy target status.",
			DetailCode: "runtime_healthy",
			Metrics:    metrics,
			Href:       &href,
		},
	}
}

func (s *ChangePreflightService) evaluateClusterConflictsCheck(
	ctx context.Context,
	pctx *PreflightChangeContext,
	getClusterIDs func(context.Context) ([]uint64, error),
) preflightCheckOutcome {
	href := "/changes"
	if pctx.TargetResourceID == nil || *pctx.TargetResourceID == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Change has no target resource bound; cluster conflict check skipped.",
				DetailCode: "no_target_resource",
				Metrics:    map[string]any{},
				Href:       &href,
			},
		}
	}
	clusterIDs, err := getClusterIDs(ctx)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	conflicts, err := s.repo.ListActiveExecutionConflictsForResources(ctx, pctx.Change.ID, clusterIDs)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	visibleKeys := make([]string, 0)
	restrictedCount := 0
	for _, c := range conflicts {
		if c.Visible && c.ExecutionKey != "" {
			if len(visibleKeys) < 10 {
				visibleKeys = append(visibleKeys, c.ExecutionKey)
			}
		} else {
			restrictedCount++
		}
	}
	metrics := map[string]any{
		"conflictCount":           len(conflicts),
		"clusterResourceCount":    len(clusterIDs),
		"visibleExecutionKeys":    visibleKeys,
		"restrictedConflictCount": restrictedCount,
	}
	if len(conflicts) > 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusRed,
				Severity:   model.PreflightSeverityHardBlock,
				Summary:    fmt.Sprintf("%d active or unreconciled SQL execution(s) conflict on target or cluster peers.", len(conflicts)),
				DetailCode: "active_execution_conflict",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	return preflightCheckOutcome{
		item: model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "No active or unreconciled SQL executions detected on target or cluster peers.",
			DetailCode: "no_cluster_conflicts",
			Metrics:    metrics,
			Href:       &href,
		},
	}
}

func (s *ChangePreflightService) evaluateTableWritePeakCheck(
	ctx context.Context,
	pctx *PreflightChangeContext,
	now time.Time,
	getDiagState func(context.Context) (PreflightDiagSnapshotState, error),
) preflightCheckOutcome {
	if pctx.TargetResourceID == nil || *pctx.TargetResourceID == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Change has no target resource bound; table write peak is unknown.",
				DetailCode: "no_target_resource",
				Metrics:    map[string]any{},
			},
		}
	}
	href := fmt.Sprintf("/databases/%d/workload", *pctx.TargetResourceID)
	tables, defaultDB := extractPreflightTargetTables(pctx)
	if len(tables) == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "No target SQL tables detected to evaluate table write workload.",
				DetailCode: "no_sql_tables_detected",
				Metrics:    map[string]any{"tablesEvaluated": 0},
				Href:       &href,
			},
		}
	}
	st, err := getDiagState(ctx)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	if !st.Configured || st.TargetGeneration == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Target table workload telemetry is not configured.",
				DetailCode: "workload_telemetry_unavailable",
				Metrics:    map[string]any{"tablesEvaluated": len(tables)},
				Href:       &href,
			},
		}
	}
	rows, err := s.repo.ListTableWorkloadSnapshots24h(ctx, *pctx.TargetResourceID, st.TargetGeneration, tables, defaultDB, now.Add(-24*time.Hour))
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	if len(rows) == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "No 24-hour workload snapshots found for the target table(s).",
				DetailCode: "workload_telemetry_unavailable",
				Metrics:    map[string]any{"tablesEvaluated": len(tables)},
				Href:       &href,
			},
		}
	}
	prof := ComputeWorkloadDiurnalProfile(*pctx.TargetResourceID, rows)
	if prof.Status != model.DBHealthCheckAvailable {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Insufficient table workload deltas to establish a 24-hour write baseline.",
				DetailCode: "workload_telemetry_unavailable",
				Metrics:    map[string]any{"tablesEvaluated": len(tables)},
				Href:       &href,
			},
		}
	}

	// Compare recent 30m write rate (rows/sec) against 24h peak hourly write rate.
	recentCutoff := now.Add(-30 * time.Minute)
	var recentWrites uint64
	var recentIntervalSec uint64
	hourWrites := make([]uint64, 24)
	hourIntervalSec := make([]uint64, 24)
	for _, r := range rows {
		if r.CounterResetDetected {
			continue
		}
		var w uint64
		if r.DeltaInsertRows != nil {
			w += *r.DeltaInsertRows
		}
		if r.DeltaUpdateRows != nil {
			w += *r.DeltaUpdateRows
		}
		if r.DeltaDeleteRows != nil {
			w += *r.DeltaDeleteRows
		}
		sec := uint64(60)
		if r.IntervalSec != nil && *r.IntervalSec > 0 {
			sec = uint64(*r.IntervalSec)
		}
		h := r.CapturedAt.UTC().Hour()
		if h >= 0 && h < 24 {
			hourWrites[h] += w
			hourIntervalSec[h] += sec
		}
		if !r.CapturedAt.UTC().Before(recentCutoff) {
			recentWrites += w
			recentIntervalSec += sec
		}
	}
	var peakRate float64
	for h := 0; h < 24; h++ {
		if hourIntervalSec[h] == 0 {
			continue
		}
		rate := float64(hourWrites[h]) / float64(hourIntervalSec[h])
		if rate > peakRate {
			peakRate = rate
		}
	}
	var recentRate float64
	if recentIntervalSec > 0 {
		recentRate = float64(recentWrites) / float64(recentIntervalSec)
	}
	ratioPct := 0.0
	if peakRate > 0 {
		ratioPct = math.Round((recentRate/peakRate)*10000) / 100
	}
	currentHour := now.UTC().Hour()
	metrics := map[string]any{
		"tablesEvaluated":   len(tables),
		"currentHourUtc":    currentHour,
		"writePeakRatioPct": ratioPct,
	}
	if prof.PeakHourUTC != nil {
		metrics["peakHourUtc"] = *prof.PeakHourUTC
	}
	if prof.QuietHourUTC != nil {
		metrics["quietHourUtc"] = *prof.QuietHourUTC
	}
	isPeakHourActive := prof.PeakHourUTC != nil && *prof.PeakHourUTC == currentHour && recentWrites > 0
	if (peakRate > 0 && ratioPct >= 75.0) || isPeakHourActive {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusYellow,
				Severity:   model.PreflightSeverityWarning,
				Summary:    "Target table write throughput is near its 24-hour diurnal peak.",
				DetailCode: "write_peak_active",
				Metrics:    metrics,
				Href:       &href,
			},
		}
	}
	return preflightCheckOutcome{
		item: model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "Target table write workload is currently in an off-peak window.",
			DetailCode: "off_peak_window",
			Metrics:    metrics,
			Href:       &href,
		},
	}
}

func (s *ChangePreflightService) evaluateBlastRadiusCheck(ctx context.Context, pctx *PreflightChangeContext) preflightCheckOutcome {
	if pctx.TargetResourceID == nil || *pctx.TargetResourceID == 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Change has no target resource bound; blast radius is unknown.",
				DetailCode: "no_target_resource",
				Metrics:    map[string]any{},
			},
		}
	}
	href := fmt.Sprintf("/resources/%d", *pctx.TargetResourceID)
	if s.blastRadius == nil {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGray,
				Severity:   model.PreflightSeverityUnknown,
				Summary:    "Blast radius analyzer is unavailable.",
				DetailCode: "blast_radius_unavailable",
				Metrics:    map[string]any{},
				Href:       &href,
			},
		}
	}
	br, err := s.blastRadius.Analyze(ctx, *pctx.TargetResourceID, 3)
	if err != nil {
		return unknownCheckFromErr(err, &href)
	}
	teamIDs := make([]uint64, 0, len(br.ImpactedTeams))
	for _, t := range br.ImpactedTeams {
		if t.ID > 0 {
			teamIDs = append(teamIDs, t.ID)
		}
	}
	leadNamesByTeam := map[uint64][]string{}
	if len(teamIDs) > 0 {
		if names, lErr := s.repo.ListTeamLeadDisplayNames(ctx, teamIDs); lErr == nil {
			leadNamesByTeam = names
		}
	}

	serviceNames := make([]string, 0, len(br.ImpactedServices))
	prodImpacted := false
	for _, svc := range br.ImpactedServices {
		label := strings.TrimSpace(svc.DisplayName)
		if label == "" {
			label = svc.Name
		}
		if label != "" {
			serviceNames = append(serviceNames, sanitizePreflightText(label))
		}
		if strings.EqualFold(svc.EnvironmentTier, model.EnvironmentTierProduction) || svc.EnvironmentTier == "" {
			prodImpacted = true
		}
	}
	sort.Strings(serviceNames)

	owners := make([]model.ChangePreflightAffectedOwner, 0, len(br.ImpactedTeams))
	for _, t := range br.ImpactedTeams {
		leads := sanitizeLeadDisplayNames(leadNamesByTeam[t.ID])
		owners = append(owners, model.ChangePreflightAffectedOwner{
			TeamID:       t.ID,
			TeamSlug:     t.Slug,
			TeamName:     sanitizePreflightText(t.Name),
			LeadNames:    leads,
			ServiceNames: []string{},
		})
	}
	// Attach visible service names on first owner or across owners deterministically (zero leakage).
	if len(owners) == 1 && len(serviceNames) > 0 {
		owners[0].ServiceNames = serviceNames
	}

	metrics := map[string]any{
		"impactedServiceCount":    len(br.ImpactedServices),
		"impactedTeamCount":       len(br.ImpactedTeams),
		"restrictedImpactedCount": br.RestrictedImpactedCount,
	}
	if br.HighestTier != nil && *br.HighestTier != "" {
		metrics["highestTier"] = *br.HighestTier
	}
	targetIsProd := !model.IsNonProductionEnvironmentTier(pctx.TargetTier) && !model.IsNonProductionEnvironmentTier(pctx.Change.EnvironmentTier)
	if prodImpacted || (br.RestrictedImpactedCount > 0 && targetIsProd) {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusYellow,
				Severity:   model.PreflightSeverityWarning,
				Summary:    fmt.Sprintf("Blast radius impacts %d visible service(s) across %d team(s) (%d restricted).", len(br.ImpactedServices), len(br.ImpactedTeams), br.RestrictedImpactedCount),
				DetailCode: "upstream_services_impacted",
				Metrics:    metrics,
				Href:       &href,
			},
			affectedOwners:          owners,
			impactedServiceNames:    serviceNames,
			restrictedImpactedCount: br.RestrictedImpactedCount,
		}
	}
	if len(br.ImpactedServices) > 0 || br.RestrictedImpactedCount > 0 {
		return preflightCheckOutcome{
			item: model.ChangePreflightCheckItem{
				Status:     model.PreflightStatusGreen,
				Severity:   model.PreflightSeverityInfo,
				Summary:    fmt.Sprintf("Blast radius touches %d non-production service(s) across %d team(s).", len(br.ImpactedServices), len(br.ImpactedTeams)),
				DetailCode: "upstream_services_nonprod",
				Metrics:    metrics,
				Href:       &href,
			},
			affectedOwners:          owners,
			impactedServiceNames:    serviceNames,
			restrictedImpactedCount: br.RestrictedImpactedCount,
		}
	}
	return preflightCheckOutcome{
		item: model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGreen,
			Severity:   model.PreflightSeverityInfo,
			Summary:    "No upstream dependent services detected in blast radius.",
			DetailCode: "no_upstream_services",
			Metrics:    metrics,
			Href:       &href,
		},
		affectedOwners: owners,
	}
}

func unknownCheckFromErr(err error, href *string) preflightCheckOutcome {
	timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
	code := "check_unavailable"
	summary := "Pre-flight signal is temporarily unavailable."
	if timedOut {
		code = "check_timeout"
		summary = "Check exceeded the 3-second pre-flight budget."
	}
	return preflightCheckOutcome{
		item: model.ChangePreflightCheckItem{
			Status:     model.PreflightStatusGray,
			Severity:   model.PreflightSeverityUnknown,
			Summary:    summary,
			DetailCode: code,
			Metrics:    map[string]any{},
			Href:       href,
		},
		timedOut: timedOut,
	}
}

func extractPreflightTargetTables(pctx *PreflightChangeContext) ([]sqllint.TableRef, string) {
	seen := make(map[string]struct{})
	out := make([]sqllint.TableRef, 0)
	defaultDB := ""
	add := func(schema, tbl string) {
		tbl = strings.TrimSpace(tbl)
		if tbl == "" {
			return
		}
		schema = strings.TrimSpace(schema)
		key := strings.ToLower(schema) + "\x00" + strings.ToLower(tbl)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, sqllint.TableRef{Schema: schema, Table: tbl})
	}
	if pctx.LatestPlan != nil {
		if defaultDB == "" {
			defaultDB = pctx.LatestPlan.DatabaseName
		}
		for _, st := range pctx.LatestPlan.RenderedSteps {
			sch := st.SchemaName
			if sch == "" {
				sch = st.DatabaseName
			}
			add(sch, st.TableName)
		}
	}
	if pctx.LatestPrecheck != nil {
		if defaultDB == "" {
			defaultDB = pctx.LatestPrecheck.DatabaseName
		}
		if pctx.LatestPrecheck.Impact != nil {
			for _, t := range pctx.LatestPrecheck.Impact.Tables {
				add(t.Schema, t.TableName)
			}
		}
		if pctx.LatestPrecheck.SQLText != "" {
			for _, ref := range sqllint.ExtractTableRefs(pctx.LatestPrecheck.Engine, pctx.LatestPrecheck.SQLText) {
				add(ref.Schema, ref.Table)
			}
		}
	}
	return out, defaultDB
}

func sanitizePreflightText(s string) string {
	cleaned := strings.TrimSpace(preflightEmailLikeRE.ReplaceAllString(s, "[redacted]"))
	return cleaned
}

func sanitizeLeadDisplayNames(names []string) []string {
	out := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, raw := range names {
		n := strings.TrimSpace(raw)
		if n == "" || strings.Contains(n, "@") || preflightEmailLikeRE.MatchString(n) {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func buildPreflightNotificationDraft(
	pctx *PreflightChangeContext,
	verdict string,
	hardBlocks, warnings, unknowns int,
	owners []model.ChangePreflightAffectedOwner,
	services []string,
	restrictedCount int,
) string {
	targetName := "Unspecified target"
	if pctx.TargetDisplayName != nil && strings.TrimSpace(*pctx.TargetDisplayName) != "" {
		targetName = sanitizePreflightText(*pctx.TargetDisplayName)
	}
	tier := "unspecified"
	if pctx.TargetTier != nil && *pctx.TargetTier != "" {
		tier = *pctx.TargetTier
	} else if pctx.Change.EnvironmentTier != nil && *pctx.Change.EnvironmentTier != "" {
		tier = *pctx.Change.EnvironmentTier
	}

	windowDesc := "Not scheduled"
	if pctx.Change.ScheduledExecution != nil && pctx.Change.ScheduledExecution.ScheduledExecuteAt != nil {
		windowDesc = "Scheduled UTC: " + pctx.Change.ScheduledExecution.ScheduledExecuteAt.UTC().Format(time.RFC3339)
	} else if pctx.Change.PlannedStartAt != nil && pctx.Change.PlannedEndAt != nil {
		windowDesc = pctx.Change.PlannedStartAt.UTC().Format(time.RFC3339) + " .. " + pctx.Change.PlannedEndAt.UTC().Format(time.RFC3339)
	} else if pctx.Change.PlannedStartAt != nil {
		windowDesc = pctx.Change.PlannedStartAt.UTC().Format(time.RFC3339)
	}

	rollbackDesc := "No rollback plan recorded"
	if pctx.Change.RollbackPlan != nil && strings.TrimSpace(*pctx.Change.RollbackPlan) != "" {
		rollbackDesc = "Rollback procedure documented on change ticket"
	} else if pctx.Change.ExecutionKind == model.ChangeExecutionKindManagedSQL {
		rollbackDesc = "Managed SQL execution recovery coordinates enabled"
	}

	ownerParts := make([]string, 0, len(owners))
	for _, o := range owners {
		if len(o.LeadNames) > 0 {
			ownerParts = append(ownerParts, fmt.Sprintf("%s (leads: %s)", o.TeamName, strings.Join(o.LeadNames, ", ")))
		} else {
			ownerParts = append(ownerParts, o.TeamName)
		}
	}
	ownerLine := "None detected"
	if len(ownerParts) > 0 {
		ownerLine = strings.Join(ownerParts, "; ")
	}
	serviceLine := "None detected"
	if len(services) > 0 {
		serviceLine = strings.Join(services, ", ")
	}
	if restrictedCount > 0 {
		if len(services) > 0 {
			serviceLine += fmt.Sprintf(" (+%d restricted)", restrictedCount)
		} else {
			serviceLine = fmt.Sprintf("%d restricted service(s)", restrictedCount)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[ControlHub Change Pre-Flight] %s: %s\n", pctx.Change.ChangeKey, sanitizePreflightText(pctx.Change.Title))
	fmt.Fprintf(&b, "Target: %s (%s)\n", targetName, tier)
	fmt.Fprintf(&b, "Window: %s\n", windowDesc)
	fmt.Fprintf(&b, "Verdict: %s (hard blocks: %d, warnings: %d, unknown: %d)\n", strings.ToUpper(verdict), hardBlocks, warnings, unknowns)
	fmt.Fprintf(&b, "Impacted Services: %s\n", serviceLine)
	fmt.Fprintf(&b, "Affected Teams: %s\n", ownerLine)
	fmt.Fprintf(&b, "Rollback Readiness: %s", rollbackDesc)
	return b.String()
}
