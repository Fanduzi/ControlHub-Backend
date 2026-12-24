package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const (
	dbHealthRefreshMinInterval   = 15 * time.Second
	dbHealthSweepSubTimeout      = 3500 * time.Millisecond
	dbHealthForecastLookbackDays = 30
	dbHealthHistoryLimit         = 60
)

// ErrDBHealthPolicyNotFound indicates a scoring policy scope row does not exist.
var ErrDBHealthPolicyNotFound = errors.New("health scoring policy not found")

// DBHealthProfileCollector collects cross-engine read-only health metadata and
// single-table size + DDL snapshots.
type DBHealthProfileCollector interface {
	CollectHealthProfile(
		ctx context.Context,
		engine, rawDSN string,
		policy dbdiag.DSNPolicy,
		pin dbdiag.TargetPin,
	) (dbdiag.RawHealthProfileCollectResult, error)
	CollectSingleTableSnapshot(
		ctx context.Context,
		engine, rawDSN string,
		policy dbdiag.DSNPolicy,
		pin dbdiag.TargetPin,
		databaseName, tableName string,
	) (dbdiag.SingleTableCaptureResult, error)
}

// DBHealthProfileRepository defines generation-isolated persistence and scoped
// fleet/target reads for health profiles, scoring policies, table sizes, and
// canonical DDL snapshots.
type DBHealthProfileRepository interface {
	ListHealthScoringPolicies(ctx context.Context) ([]model.DBHealthScoringPolicy, error)
	UpsertHealthScoringPolicy(
		ctx context.Context,
		actorUserID uint64,
		scopeKey string,
		req model.DBHealthScoringPolicyUpsertRequest,
		now time.Time,
	) (model.DBHealthScoringPolicy, error)
	DeleteHealthScoringPolicy(ctx context.Context, actorUserID uint64, scopeKey string) (bool, error)

	RecordTableSizeSnapshotBatch(
		ctx context.Context,
		resourceID, expectedGeneration uint64,
		engine string,
		capturedAt time.Time,
		samples []dbdiag.RawTableSizeSample,
	) (bool, error)
	RecordTableSchemaSnapshotsIfChanged(
		ctx context.Context,
		resourceID, expectedGeneration uint64,
		engine string,
		capturedAt time.Time,
		captures []TableSchemaCanonicalWrite,
	) (int, error)
	RecordHealthProfileSnapshot(
		ctx context.Context,
		resourceID, expectedGeneration uint64,
		row model.DBHealthProfileSnapshotRow,
	) (bool, error)

	GetLatestHealthProfileSnapshot(ctx context.Context, resourceID, targetGeneration uint64) (*model.DBHealthProfileSnapshotRow, error)
	GetHealthProfileScoreNearTime(ctx context.Context, resourceID, targetGeneration uint64, targetTime time.Time) (*int, error)
	ListHealthProfileScoreHistory(ctx context.Context, resourceID, targetGeneration uint64, limit int) ([]model.DBHealthScoreHistoryPoint, error)
	ListTargetStorageSeries(ctx context.Context, resourceID, targetGeneration uint64, since time.Time, limit int) ([]model.DBHealthCapacityPoint, error)
	GetLatestDiagnosticRuntimeSignals(ctx context.Context, resourceID, targetGeneration uint64) (DBDiagRuntimeStabilitySignals, error)
	ListFleetHealthSummary(
		ctx context.Context,
		environmentID *uint64,
		gradeFilter string,
		excludeProduction bool,
		now time.Time,
	) (model.DBFleetHealthSummaryResponse, error)
}

// TableSchemaCanonicalWrite holds one normalized canonical DDL ready for
// SHA-256 deduplicated persistence in db_table_schema_snapshots.
type TableSchemaCanonicalWrite struct {
	DatabaseName       string
	TableName          string
	CanonicalDDLSHA256 string
	CanonicalDDL       string
}

// WithHealthProfileRepo attaches health profile & scoring policy persistence.
func (s *DBDiagnosticsService) WithHealthProfileRepo(r DBHealthProfileRepository) *DBDiagnosticsService {
	if s != nil {
		s.healthProfileRepo = r
	}
	return s
}

// WithHealthProfileCollector attaches an explicit health profile collector seam
// (production defaults to dbdiag.MultiEngineCollector via s.collector).
func (s *DBDiagnosticsService) WithHealthProfileCollector(c DBHealthProfileCollector) *DBDiagnosticsService {
	if s != nil {
		s.healthProfileCollector = c
	}
	return s
}

func (s *DBDiagnosticsService) resolveHealthProfileCollector() DBHealthProfileCollector {
	if s.healthProfileCollector != nil {
		return s.healthProfileCollector
	}
	if c, ok := s.collector.(DBHealthProfileCollector); ok {
		return c
	}
	return nil
}

func (s *DBDiagnosticsService) reserveHealthRefreshSlot(resourceID uint64, now time.Time) (func(), error) {
	s.mu.Lock()
	if s.lastHealthRefresh == nil {
		s.lastHealthRefresh = make(map[uint64]time.Time)
	}
	if last, ok := s.lastHealthRefresh[resourceID]; ok && now.Sub(last) < dbHealthRefreshMinInterval {
		s.mu.Unlock()
		return nil, ErrQueryRateLimited
	}
	if s.totalInFlight >= dbDiagMaxGlobal || s.targetInFlight[resourceID] >= dbDiagMaxPerTarget {
		s.mu.Unlock()
		return nil, ErrQueryRateLimited
	}
	s.lastHealthRefresh[resourceID] = now
	s.totalInFlight++
	s.targetInFlight[resourceID]++
	s.mu.Unlock()

	return func() {
		s.mu.Lock()
		s.totalInFlight--
		if s.targetInFlight[resourceID] <= 1 {
			delete(s.targetInFlight, resourceID)
		} else {
			s.targetInFlight[resourceID]--
		}
		s.mu.Unlock()
	}, nil
}

// ListHealthScoringPolicies returns all configured admin scoring policies plus
// the built-in default template (strictly fresh global admin only).
func (s *DBDiagnosticsService) ListHealthScoringPolicies(
	ctx context.Context,
	actor AuthenticatedUser,
) (model.DBHealthScoringPolicyListResponse, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBHealthScoringPolicyListResponse{}, ErrQueryCredentialForbidden
	}
	if s.healthProfileRepo == nil {
		return model.DBHealthScoringPolicyListResponse{}, errors.New("health profile repository is not configured")
	}
	items, err := s.healthProfileRepo.ListHealthScoringPolicies(ctx)
	if err != nil {
		return model.DBHealthScoringPolicyListResponse{}, err
	}
	if items == nil {
		items = []model.DBHealthScoringPolicy{}
	}
	return model.DBHealthScoringPolicyListResponse{
		Items: items,
		BuiltInDefault: model.DBHealthScoringPolicyTemplate{
			ScopeKey:   model.DBHealthPolicyScopeDefault,
			Weights:    model.DefaultDBHealthScoringWeights(),
			Thresholds: model.DefaultDBHealthScoringThresholds(),
		},
	}, nil
}

// UpsertHealthScoringPolicy validates weights (sum == 100), thresholds, scopeKey,
// and optional optimistic expectedVersion, persisting and auditing the change.
func (s *DBDiagnosticsService) UpsertHealthScoringPolicy(
	ctx context.Context,
	actor AuthenticatedUser,
	scopeKey string,
	req model.DBHealthScoringPolicyUpsertRequest,
) (model.DBHealthScoringPolicy, error) {
	if !isGlobalAdminUser(actor) {
		return model.DBHealthScoringPolicy{}, ErrQueryCredentialForbidden
	}
	if s.healthProfileRepo == nil {
		return model.DBHealthScoringPolicy{}, errors.New("health profile repository is not configured")
	}
	validKey, err := model.ValidateDBHealthPolicyScopeKey(scopeKey)
	if err != nil {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := req.Weights.Validate(); err != nil {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if err := req.Thresholds.Validate(); err != nil {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if req.ExpectedVersion != nil && *req.ExpectedVersion == 0 {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("%w: expectedVersion must be a positive integer", ErrValidationFailed)
	}
	return s.healthProfileRepo.UpsertHealthScoringPolicy(ctx, actor.ID, validKey, req, s.clock.Now().UTC())
}

// DeleteHealthScoringPolicy deletes a custom scoring policy (reverting that
// scope to default/built-in defaults). Deleting a non-customized scope returns
// ErrValidationFailed (400) for 'default' or ErrDBHealthPolicyNotFound (404).
func (s *DBDiagnosticsService) DeleteHealthScoringPolicy(
	ctx context.Context,
	actor AuthenticatedUser,
	scopeKey string,
) error {
	if !isGlobalAdminUser(actor) {
		return ErrQueryCredentialForbidden
	}
	if s.healthProfileRepo == nil {
		return errors.New("health profile repository is not configured")
	}
	validKey, err := model.ValidateDBHealthPolicyScopeKey(scopeKey)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	deleted, err := s.healthProfileRepo.DeleteHealthScoringPolicy(ctx, actor.ID, validKey)
	if err != nil {
		return err
	}
	if !deleted {
		if validKey == model.DBHealthPolicyScopeDefault {
			return fmt.Errorf("%w: default scoring policy is not customized", ErrValidationFailed)
		}
		return ErrDBHealthPolicyNotFound
	}
	return nil
}

// GetFleetHealthSummary serves GET /databases/health-summary in a single
// batched scoped query, honoring live AccessScope and production MFA gating.
func (s *DBDiagnosticsService) GetFleetHealthSummary(
	ctx context.Context,
	actor *AuthenticatedUser,
	environmentID *uint64,
	gradeFilter string,
) (model.DBFleetHealthSummaryResponse, error) {
	if s.healthProfileRepo == nil {
		return model.DBFleetHealthSummaryResponse{}, errors.New("health profile repository is not configured")
	}
	if environmentID != nil && *environmentID == 0 {
		return model.DBFleetHealthSummaryResponse{}, fmt.Errorf("%w: environmentId must be positive", ErrValidationFailed)
	}
	normGrade := ""
	if strings.TrimSpace(gradeFilter) != "" {
		g, err := model.ValidateDBHealthGrade(gradeFilter)
		if err != nil {
			return model.DBFleetHealthSummaryResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		normGrade = g
	}
	excludeProd := false
	if state, ok := ActorMFAStateFromContext(ctx); ok && state.RequireForProductionAccess && !state.Enrolled {
		excludeProd = true
	}
	resp, err := s.healthProfileRepo.ListFleetHealthSummary(ctx, environmentID, normGrade, excludeProd, s.clock.Now().UTC())
	if err != nil {
		return model.DBFleetHealthSummaryResponse{}, err
	}
	if resp.Items == nil {
		resp.Items = []model.DBFleetHealthSummaryItem{}
	}
	return resp, nil
}

// GetHealthProfile serves GET /databases/{id}/health-profile with live
// AccessScope 404 isolation, fail-closed production MFA, optional operator-only
// throttled live refresh (personal tokens strictly read persisted snapshots),
// capacity forecast, 24h diurnal workload profile, and score history.
func (s *DBDiagnosticsService) GetHealthProfile(
	ctx context.Context,
	actor *AuthenticatedUser,
	resourceID uint64,
	refresh bool,
) (model.DBHealthProfileResponse, error) {
	if resourceID == 0 {
		return model.DBHealthProfileResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if s.healthProfileRepo == nil || s.workloadRepo == nil {
		return model.DBHealthProfileResponse{}, errors.New("health profile repository is not configured")
	}

	live, err := s.workloadRepo.GetLiveResourceInfoWithScope(ctx, resourceID)
	if err != nil {
		return model.DBHealthProfileResponse{}, err
	}
	if live == nil || live.ResourceType != string(model.ResourceTypeDatabaseInstance) {
		return model.DBHealthProfileResponse{}, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBHealthProfileResponse{}, err
	}

	wholeInstanceRedacted := !canViewWholeInstanceDetailFromContext(ctx, actor)
	isPersonalToken := IsPersonalMachineContext(ctx)

	baseResp := func(engine string, gen uint64, capStatus, capReason string) model.DBHealthProfileResponse {
		var reasonPtr *string
		if strings.TrimSpace(capReason) != "" {
			r := strings.TrimSpace(capReason)
			reasonPtr = &r
		}
		resp := model.DBHealthProfileResponse{
			ResourceID:            live.ResourceID,
			ResourceName:          live.ResourceName,
			Engine:                engine,
			TargetGeneration:      gen,
			CapabilityStatus:      capStatus,
			CapabilityReason:      reasonPtr,
			WholeInstanceRedacted: wholeInstanceRedacted,
			Grade:                 model.DBHealthGradeUnknown,
			PolicyScopeKey:        model.DBHealthPolicyScopeDefault,
			PolicyVersion:         1,
			CapacityForecast: model.DBHealthCapacityForecast{
				ThresholdBytes: uint64(model.DefaultDBHealthScoringThresholds().CapacityTargetGiB * bytesPerGiB),
				Status:         model.DBHealthCheckUnavailable,
				Series:         []model.DBHealthCapacityPoint{},
			},
			WorkloadProfile: model.DBHealthWorkloadProfile{
				Status:          model.DBHealthCheckUnavailable,
				HotTables:       []model.DBHealthWorkloadTableItem{},
				ColdTables:      []model.DBHealthWorkloadTableItem{},
				DiurnalUTCHours: []model.DBHealthDiurnalHourItem{},
			},
		}
		model.NormalizeDBHealthProfileResponse(&resp)
		return resp
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBHealthProfileResponse{}, err
	}
	if state == nil || state.OutOfScope {
		eng := strings.ToLower(strings.TrimSpace(live.ProfileEngine))
		if eng != "" && eng != model.DBDiagEngineMySQL && eng != model.DBDiagEngineTiDB && eng != model.DBDiagEnginePostgreSQL &&
			eng != "mariadb" && eng != "percona" {
			return baseResp(eng, 0, model.DBHealthCapUnsupported, "Database health profile supports MySQL, TiDB, and PostgreSQL targets."), nil
		}
		if eng == "" {
			eng = model.DBDiagEngineMySQL
		}
		return baseResp(eng, 0, model.DBHealthCapUnconfigured, "No database diagnostic target is bound to this database instance."), nil
	}
	if !state.Target.Enabled {
		return baseResp(state.Target.Engine, state.Target.TargetGeneration, model.DBHealthCapUnconfigured, "Database diagnostic target is currently disabled."), nil
	}

	drifted := state.Live.Archived ||
		state.Live.ResourceType != string(model.ResourceTypeDatabaseInstance) ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort
	if drifted {
		if refresh && !isPersonalToken {
			return model.DBHealthProfileResponse{}, ErrDBDiagTargetDrift
		}
		return baseResp(state.Target.Engine, state.Target.TargetGeneration, model.DBHealthCapDrift, "Diagnostic target endpoint drifted from live CMDB host/port binding."), nil
	}

	// Human-only throttled refresh (personal ops:read tokens strictly read persisted snapshots).
	if refresh && !isPersonalToken && actor != nil && actor.ID > 0 {
		if err := s.captureAndPersistHealthProfile(ctx, state, nil, time.Time{}, true); err != nil {
			return model.DBHealthProfileResponse{}, err
		}
	}

	latest, err := s.healthProfileRepo.GetLatestHealthProfileSnapshot(ctx, state.Target.ResourceID, state.Target.TargetGeneration)
	if err != nil {
		return model.DBHealthProfileResponse{}, err
	}
	if latest == nil {
		return baseResp(state.Target.Engine, state.Target.TargetGeneration, model.DBHealthCapUnavailable, "No health profile snapshot has been captured yet. Run a refresh or wait for the scheduled diagnostics sweep."), nil
	}

	// Re-resolve current score delta (~24h ago) and score history cleanly.
	prevScore, err := s.healthProfileRepo.GetHealthProfileScoreNearTime(ctx, state.Target.ResourceID, state.Target.TargetGeneration, latest.CapturedAt.Add(-24*time.Hour))
	if err != nil {
		return model.DBHealthProfileResponse{}, err
	}
	var scoreDelta *int
	if latest.OverallScore != nil && prevScore != nil {
		d := *latest.OverallScore - *prevScore
		scoreDelta = &d
	}

	history, err := s.healthProfileRepo.ListHealthProfileScoreHistory(ctx, state.Target.ResourceID, state.Target.TargetGeneration, dbHealthHistoryLimit)
	if err != nil {
		return model.DBHealthProfileResponse{}, err
	}

	capAt := latest.CapturedAt.UTC()
	resp := model.DBHealthProfileResponse{
		ResourceID:            state.Target.ResourceID,
		ResourceName:          state.Live.ResourceName,
		Engine:                latest.Engine,
		TargetGeneration:      latest.TargetGeneration,
		CapturedAt:            &capAt,
		CapabilityStatus:      latest.CapabilityStatus,
		CapabilityReason:      latest.Profile.CapabilityReason,
		WholeInstanceRedacted: wholeInstanceRedacted,
		OverallScore:          latest.OverallScore,
		Grade:                 latest.Grade,
		ScoreDelta24h:         scoreDelta,
		PolicyScopeKey:        latest.PolicyScopeKey,
		PolicyVersion:         latest.PolicyVersion,
		Dimensions:            latest.Profile.Dimensions,
		Checks:                latest.Profile.Checks,
		Findings:              latest.Profile.Findings,
		CapacityForecast:      latest.Profile.CapacityForecast,
		WorkloadProfile:       latest.Profile.WorkloadProfile,
		ScoreHistory:          history,
	}
	if wholeInstanceRedacted {
		// Suppress whole-instance runtime details on scoped non-admin readers while keeping metadata findings safe.
		filtered := make([]model.DBHealthFinding, 0, len(resp.Findings))
		for _, f := range resp.Findings {
			if f.Code == model.DBHealthFindingRuntimeInstability {
				continue
			}
			filtered = append(filtered, f)
		}
		resp.Findings = filtered
	}
	model.NormalizeDBHealthProfileResponse(&resp)
	return resp, nil
}

// captureAndPersistHealthProfile executes one bounded cross-engine health
// profile probe, persists size & deduplicated canonical DDL snapshots, computes
// capacity forecast + 24h diurnal profile + deterministic score, and saves one
// db_health_profile_snapshots row guarded by expectedGeneration.
func (s *DBDiagnosticsService) captureAndPersistHealthProfile(
	ctx context.Context,
	state *DBDiagTargetWithLiveState,
	prebuiltRuntime *DBDiagRuntimeStabilitySignals,
	probeDeadline time.Time,
	isInteractiveRefresh bool,
) error {
	hc := s.resolveHealthProfileCollector()
	if hc == nil || s.keyring == nil || s.healthProfileRepo == nil {
		return errors.New("health profile collector or repository is not configured")
	}
	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	if isInteractiveRefresh {
		release, slotErr := s.reserveHealthRefreshSlot(state.Target.ResourceID, now)
		if slotErr != nil {
			return slotErr
		}
		defer release()
	}

	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
	if err != nil {
		return errors.New("failed to decrypt diagnostic credential")
	}

	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	timeout := dbDiagNonProdTimeout
	if tier == "" || tier == model.EnvironmentTierProduction {
		timeout = dbDiagProdTimeout
	}
	if !isInteractiveRefresh {
		timeout = dbHealthSweepSubTimeout
	}
	if !probeDeadline.IsZero() {
		rem := time.Until(probeDeadline)
		if rem < 500*time.Millisecond {
			return context.DeadlineExceeded
		}
		if rem < timeout {
			timeout = rem
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
	raw, collectErr := hc.CollectHealthProfile(probeCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin)
	cancel()
	if collectErr != nil {
		switch {
		case errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch):
			return ErrDBDiagTargetDrift
		case errors.Is(collectErr, dbdiag.ErrUnsupportedEngine):
			return ErrDBDiagTargetUnsupported
		case errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged):
			return ErrDBDiagCredentialOverprivileged
		default:
			return ErrDBDiagUnreachable
		}
	}

	capturedAt := raw.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = now
	}

	// 1. Persist per-table size snapshots (generation-guarded).
	if len(raw.TableSizes) > 0 {
		persisted, wErr := s.healthProfileRepo.RecordTableSizeSnapshotBatch(
			ctx,
			state.Target.ResourceID,
			state.Target.TargetGeneration,
			state.Target.Engine,
			capturedAt,
			raw.TableSizes,
		)
		if wErr != nil {
			return fmt.Errorf("persist table size snapshots: %w", wErr)
		}
		if !persisted {
			if isInteractiveRefresh {
				return ErrDBDiagTargetDrift
			}
			return nil
		}
	}

	// 2. Normalize and deduplicate canonical DDL snapshots.
	if len(raw.SchemaCaptures) > 0 {
		writes := make([]TableSchemaCanonicalWrite, 0, len(raw.SchemaCaptures))
		for _, capItem := range raw.SchemaCaptures {
			canon, sha, nErr := dbdiag.NormalizeCanonicalDDL(state.Target.Engine, capItem.RawDDL)
			if nErr != nil {
				continue
			}
			writes = append(writes, TableSchemaCanonicalWrite{
				DatabaseName:       capItem.DatabaseName,
				TableName:          capItem.TableName,
				CanonicalDDLSHA256: sha,
				CanonicalDDL:       canon,
			})
		}
		if len(writes) > 0 {
			if _, sErr := s.healthProfileRepo.RecordTableSchemaSnapshotsIfChanged(
				ctx,
				state.Target.ResourceID,
				state.Target.TargetGeneration,
				state.Target.Engine,
				capturedAt,
				writes,
			); sErr != nil {
				return fmt.Errorf("persist canonical table schema snapshots: %w", sErr)
			}
		}
	}

	// 3. Resolve effective scoring policy (engine -> tier -> default -> built-in).
	policies, err := s.healthProfileRepo.ListHealthScoringPolicies(ctx)
	if err != nil {
		return err
	}
	scopeKey, policyVer, weights, thresholds := ResolveHealthScoringPolicy(policies, state.Target.Engine, tier)

	// 4. Compute capacity forecast strictly from full-target health profile
	// storage history (db_health_profile_snapshots.total_storage_bytes) plus the
	// current full-target aggregate (never distorted by single-table refreshes
	// or the 200-table per-table size sample cap).
	var capacityForecast model.DBHealthCapacityForecast
	if raw.TotalUserStorage != nil {
		series, sErr := s.healthProfileRepo.ListTargetStorageSeries(
			ctx,
			state.Target.ResourceID,
			state.Target.TargetGeneration,
			capturedAt.Add(-dbHealthForecastLookbackDays*24*time.Hour),
			120,
		)
		if sErr != nil {
			return sErr
		}
		currentPt := model.DBHealthCapacityPoint{
			CapturedAt: capturedAt,
			TotalBytes: raw.TotalUserStorage.TotalBytes,
			DataBytes:  raw.TotalUserStorage.DataBytes,
			IndexBytes: raw.TotalUserStorage.IndexBytes,
		}
		if len(series) > 0 && series[len(series)-1].CapturedAt.Equal(capturedAt) {
			series[len(series)-1] = currentPt
		} else {
			series = append(series, currentPt)
		}
		capacityForecast = ComputeLinearRegressionCapacityForecast(series, thresholds.CapacityTargetGiB)
	} else {
		capacityForecast = ComputeLinearRegressionCapacityForecast(nil, thresholds.CapacityTargetGiB)
	}

	// 5. Compute hot/cold & 24h UTC diurnal profile from Phase 1 workload snapshots.
	var workloadProfile model.DBHealthWorkloadProfile
	if s.workloadRepo != nil {
		wlRows, wlTruncated, wlErr := s.workloadRepo.ListTableWorkloadSnapshots(
			ctx,
			state.Target.ResourceID,
			state.Target.TargetGeneration,
			capturedAt.Add(-24*time.Hour),
			capturedAt,
			"",
		)
		if wlErr == nil {
			workloadProfile = ComputeWorkloadDiurnalProfile(state.Target.ResourceID, wlRows)
			if wlTruncated && workloadProfile.Status == model.DBHealthCheckAvailable {
				workloadProfile.Status = model.DBHealthCheckPartial
			}
		} else {
			workloadProfile = ComputeWorkloadDiurnalProfile(state.Target.ResourceID, nil)
		}
	} else {
		workloadProfile = ComputeWorkloadDiurnalProfile(state.Target.ResourceID, nil)
	}

	// 6. Load runtime stability signals from latest overview or caller's prebuilt overview.
	var runtimeSignals DBDiagRuntimeStabilitySignals
	if prebuiltRuntime != nil {
		runtimeSignals = *prebuiltRuntime
	} else {
		runtimeSignals, _ = s.healthProfileRepo.GetLatestDiagnosticRuntimeSignals(ctx, state.Target.ResourceID, state.Target.TargetGeneration)
	}

	// 7. Score & persist health profile snapshot.
	capStatus, _, overallScore, grade, storedPayload := EvaluateHealthProfileScore(
		state.Target.ResourceID,
		state.Target.Engine,
		raw,
		runtimeSignals,
		capacityForecast,
		workloadProfile,
		scopeKey,
		policyVer,
		weights,
		thresholds,
	)

	row := model.DBHealthProfileSnapshotRow{
		ResourceID:                 state.Target.ResourceID,
		TargetGeneration:           state.Target.TargetGeneration,
		Engine:                     state.Target.Engine,
		CapturedAt:                 capturedAt,
		CapabilityStatus:           capStatus,
		OverallScore:               overallScore,
		Grade:                      grade,
		PolicyScopeKey:             scopeKey,
		PolicyVersion:              policyVer,
		TotalStorageBytes:          capacityForecast.TotalStorageBytes,
		EstimatedDailyGrowthBytes:  capacityForecast.EstimatedDailyGrowthBytes,
		DaysUntilCapacityThreshold: capacityForecast.DaysUntilThreshold,
		Profile:                    storedPayload,
	}
	persisted, err := s.healthProfileRepo.RecordHealthProfileSnapshot(ctx, state.Target.ResourceID, state.Target.TargetGeneration, row)
	if err != nil {
		return fmt.Errorf("persist health profile snapshot: %w", err)
	}
	if !persisted && isInteractiveRefresh {
		return ErrDBDiagTargetDrift
	}
	return nil
}

// collectSweepHealthProfile executes a best-effort bounded health profile
// capture inside sweepOneTarget without slowing or breaking overview sweeps.
func (s *DBDiagnosticsService) collectSweepHealthProfile(
	ctx context.Context,
	state *DBDiagTargetWithLiveState,
	ov dbdiag.OverviewResult,
	probeDeadline time.Time,
) {
	if s.healthProfileRepo == nil || state == nil {
		return
	}
	if s.resolveHealthProfileCollector() == nil {
		return
	}
	var dlDelta *uint32
	if ov.Deadlocks.Delta != nil {
		v := uint32(*ov.Deadlocks.Delta)
		dlDelta = &v
	}
	var blocked *uint32
	if ov.Locks.BlockedSessions != nil {
		v := uint32(*ov.Locks.BlockedSessions)
		blocked = &v
	}
	runtime := DBDiagRuntimeStabilitySignals{
		Available:        true,
		Status:           ov.Status,
		ReplicationLagMs: ov.Replication.MaxLagMs,
		BlockedSessions:  blocked,
		MaxLockWaitMs:    ov.Locks.MaxLockWaitMs,
		DeadlockDelta:    dlDelta,
	}
	_ = s.captureAndPersistHealthProfile(ctx, state, &runtime, probeDeadline, false)
}
