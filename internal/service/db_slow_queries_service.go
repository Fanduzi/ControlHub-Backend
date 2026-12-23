package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
	"github.com/fan/controlhub/internal/sqllint"
	"vitess.io/vitess/go/vt/sqlparser"
)

const (
	defaultSlowQueryTrendHours = 24
	maxSlowQueryTrendHours     = 168
)

// WithSlowQueryRepo attaches generation-isolated slow query snapshot storage.
func (s *DBDiagnosticsService) WithSlowQueryRepo(r DBSlowQueryRepository) *DBDiagnosticsService {
	if s != nil {
		s.slowQueryRepo = r
	}
	return s
}

// WithDraftStore attaches the atomic managed_sql ChangeRequest draft store used
// by POST /databases/{id}/slow-queries/draft-index-change.
func (s *DBDiagnosticsService) WithDraftStore(store ManagedSQLDraftStore) *DBDiagnosticsService {
	if s != nil {
		s.draftStore = store
	}
	return s
}

// WithSQLAuditRuleService attaches the live per-environment SQL audit rule resolver.
func (s *DBDiagnosticsService) WithSQLAuditRuleService(resolver SQLAuditRulePolicyResolver) *DBDiagnosticsService {
	if s != nil {
		s.auditRules = resolver
	}
	return s
}

func computeLiveDelta(prev, cur model.DBDiagSlowDigestItem) DBSlowQueryDelta {
	if cur.CountStar < prev.CountStar ||
		cur.TotalLatencyMs+0.01 < prev.TotalLatencyMs ||
		cur.RowsExamined < prev.RowsExamined ||
		cur.FullScanCount < prev.FullScanCount {
		return DBSlowQueryDelta{CounterResetDetected: true}
	}
	dCount := cur.CountStar - prev.CountStar
	dLat := model.RoundTwoDecimals(math.Max(0, cur.TotalLatencyMs-prev.TotalLatencyMs))
	dRows := cur.RowsExamined - prev.RowsExamined
	dFull := cur.FullScanCount - prev.FullScanCount
	return DBSlowQueryDelta{
		DeltaCountStar:       &dCount,
		DeltaTotalLatencyMs:  &dLat,
		DeltaRowsExamined:    &dRows,
		DeltaFullScanCount:   &dFull,
		CounterResetDetected: false,
	}
}

// GetSlowQueriesTop executes one live read-only Top SQL digest probe against a
// configured diagnostic target, enriches digests with latency share, closed
// heuristic risk tags, and reset-safe non-negative deltas, and persists an
// unbiased snapshot batch when unfiltered default total_latency ordering is used.
func (s *DBDiagnosticsService) GetSlowQueriesTop(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	sortBy, schemaFilter string,
	limit int,
	includeSystem bool,
) (model.DBSlowQueryTopResponse, error) {
	if resourceID == 0 {
		return model.DBSlowQueryTopResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	normSort, err := model.NormalizeDBSlowQuerySortBy(sortBy)
	if err != nil {
		return model.DBSlowQueryTopResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	trimmedSchema := strings.TrimSpace(schemaFilter)
	if len(trimmedSchema) > 128 {
		return model.DBSlowQueryTopResponse{}, fmt.Errorf("%w: schema filter must be at most 128 characters", ErrValidationFailed)
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	if s.keyring == nil {
		return model.DBSlowQueryTopResponse{}, errors.New("credential vault keyring is not configured")
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBSlowQueryTopResponse{}, err
	}
	if state == nil || state.OutOfScope {
		return model.DBSlowQueryTopResponse{}, ErrDBDiagTargetNotFound
	}
	if !state.Target.Enabled {
		return model.DBSlowQueryTopResponse{}, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBSlowQueryTopResponse{}, err
	}
	if state.Live.Archived ||
		state.Live.ResourceType != "database_instance" ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort {
		return model.DBSlowQueryTopResponse{}, ErrDBDiagTargetDrift
	}

	redacted := !canViewWholeInstanceSessionDetail(actor)
	// Prevent scoped non-admin callers from probing specific schemas or custom
	// ranking slices via scalar totals.
	if redacted && (trimmedSchema != "" || normSort != model.DBSlowQuerySortTotalLatency || includeSystem) {
		return model.DBSlowQueryTopResponse{
			ResourceID:            state.Target.ResourceID,
			ResourceName:          state.Live.ResourceName,
			TargetGeneration:      state.Target.TargetGeneration,
			Engine:                state.Target.Engine,
			CapturedAt:            s.clock.Now().UTC(),
			DetailRedactedByScope: true,
			CapabilityStatus:      model.DBDiagCapUnknown,
			SortBy:                model.DBSlowQuerySortTotalLatency,
			SchemaFilter:          "",
			Limit:                 limit,
			Items:                 []model.DBSlowQueryTopItem{},
		}, nil
	}

	cred, err := s.repo.GetCredentialByID(ctx, state.Target.DiagCredentialID)
	if err != nil {
		return model.DBSlowQueryTopResponse{}, err
	}
	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(cred.CredentialKind, cred.SecretRef), cred.DSNCiphertext)
	if err != nil {
		return model.DBSlowQueryTopResponse{}, errors.New("failed to decrypt diagnostic credential")
	}

	release, err := s.acquireTargetSlot(resourceID)
	if err != nil {
		return model.DBSlowQueryTopResponse{}, err
	}
	defer release()

	timeout := dbDiagNonProdTimeout
	if strings.EqualFold(tier, "production") || s.cfg.IsProduction {
		timeout = dbDiagProdTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pin := dbdiag.TargetPin{
		Host: state.Target.BoundHost,
		Port: state.Target.BoundPort,
	}
	policy := s.dsnPolicy(timeout)
	policy.IsProduction = strings.EqualFold(tier, "production") || s.cfg.IsProduction

	isDefaultSnapshotProbe := trimmedSchema == "" && normSort == model.DBSlowQuerySortTotalLatency && !includeSystem
	collectLimit := limit
	if redacted {
		// Fixed whole-instance top-20 aggregate independent of caller limit.
		collectLimit = 20
	} else if isDefaultSnapshotProbe && collectLimit < 20 {
		collectLimit = 20
	}

	opts := dbdiag.SlowQueryCollectOptions{
		SortBy:        normSort,
		SchemaFilter:  trimmedSchema,
		Limit:         collectLimit,
		IncludeSystem: includeSystem,
	}
	var collectRes dbdiag.SlowQueryCollectResult
	if sqCol, ok := s.collector.(DBSlowQueryCollector); ok {
		collectRes, err = sqCol.CollectSlowQueries(probeCtx, state.Target.Engine, dsn, policy, pin, opts)
	} else {
		ov, ovErr := s.collector.CollectOverview(probeCtx, state.Target.Engine, dsn, policy, pin, state.Target.Thresholds, dbdiag.CollectOptions{})
		if ovErr != nil {
			err = ovErr
		} else {
			filtered := make([]model.DBDiagSlowDigestItem, 0, len(ov.SlowDigests.Items))
			for _, it := range ov.SlowDigests.Items {
				if !includeSystem && dbdiag.IsSystemOrNoiseSlowDigest(it.SchemaName, it.DigestText) {
					continue
				}
				if trimmedSchema != "" && it.SchemaName != trimmedSchema {
					continue
				}
				filtered = append(filtered, it)
			}
			dbdiag.SortSlowDigestItems(filtered, normSort)
			if len(filtered) > collectLimit {
				filtered = filtered[:collectLimit]
			}
			collectRes = dbdiag.SlowQueryCollectResult{
				Server:     ov.Server,
				CapturedAt: ov.CapturedAt,
				SlowDigests: model.DBDiagSlowDigestsSummary{
					Status: ov.SlowDigests.Status,
					Items:  filtered,
				},
			}
		}
	}
	if err != nil {
		if errors.Is(err, dbdiag.ErrDSNHostPortMismatch) {
			return model.DBSlowQueryTopResponse{}, ErrDBDiagTargetDrift
		}
		if errors.Is(err, dbdiag.ErrUnsupportedEngine) {
			return model.DBSlowQueryTopResponse{}, ErrDBDiagTargetUnsupported
		}
		if errors.Is(err, dbdiag.ErrCredentialOverprivileged) {
			return model.DBSlowQueryTopResponse{}, ErrDBDiagCredentialOverprivileged
		}
		return model.DBSlowQueryTopResponse{}, ErrDBDiagUnreachable
	}

	capturedAt := collectRes.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = s.clock.Now().UTC()
	}

	items := dbdiag.AggregateSlowDigestItems(collectRes.SlowDigests.Items)
	dbdiag.SortSlowDigestItems(items, normSort)
	if len(items) > collectLimit {
		items = items[:collectLimit]
	}

	deltas := make(map[DBSlowQueryDigestKey]DBSlowQueryDelta, len(items))
	snapshotPersisted := false
	if s.slowQueryRepo != nil && collectRes.SlowDigests.Status == model.DBDiagCapAvailable && len(items) > 0 {
		// Persist unbiased instance-wide top-20 snapshots only on unfiltered
		// total_latency queries so filtered views never distort trend buckets.
		if isDefaultSnapshotProbe {
			batchRes, bErr := s.slowQueryRepo.RecordSlowQuerySnapshotBatch(
				ctx,
				state.Target.ResourceID,
				state.Target.TargetGeneration,
				state.Target.Engine,
				capturedAt,
				items,
			)
			if bErr == nil {
				snapshotPersisted = batchRes.Persisted
				deltas = batchRes.Deltas
			}
			if len(items) > 20 {
				extraKeys := make([]DBSlowQueryDigestKey, 0, len(items)-20)
				for _, it := range items[20:] {
					extraKeys = append(extraKeys, DBSlowQueryDigestKey{SchemaName: it.SchemaName, Digest: it.Digest})
				}
				if prevMap, pErr := s.slowQueryRepo.GetLatestSlowQueryCounters(ctx, state.Target.ResourceID, state.Target.TargetGeneration, capturedAt, extraKeys); pErr == nil {
					for _, it := range items[20:] {
						k := DBSlowQueryDigestKey{SchemaName: it.SchemaName, Digest: it.Digest}
						if prev, ok := prevMap[k]; ok {
							deltas[k] = computeLiveDelta(prev, it)
						}
					}
				}
			}
		} else {
			keys := make([]DBSlowQueryDigestKey, 0, len(items))
			for _, it := range items {
				keys = append(keys, DBSlowQueryDigestKey{SchemaName: it.SchemaName, Digest: it.Digest})
			}
			if prevMap, pErr := s.slowQueryRepo.GetLatestSlowQueryCounters(ctx, state.Target.ResourceID, state.Target.TargetGeneration, capturedAt, keys); pErr == nil {
				for _, it := range items {
					k := DBSlowQueryDigestKey{SchemaName: it.SchemaName, Digest: it.Digest}
					if prev, ok := prevMap[k]; ok {
						deltas[k] = computeLiveDelta(prev, it)
					}
				}
			}
		}
	}

	if !redacted && len(items) > limit {
		items = items[:limit]
	}

	var totalLatency float64
	var totalExecs uint64
	fullScanDigests := 0
	for _, it := range items {
		totalLatency += it.TotalLatencyMs
		totalExecs += it.CountStar
		if model.IsEligibleFullTableScanDigest(it) {
			fullScanDigests++
		}
	}
	totalLatency = model.RoundTwoDecimals(totalLatency)

	enriched := make([]model.DBSlowQueryTopItem, 0, len(items))
	for _, it := range items {
		sharePct := 0.0
		if totalLatency > 0 {
			sharePct = model.RoundTwoDecimals((it.TotalLatencyMs / totalLatency) * 100.0)
		}
		d := deltas[DBSlowQueryDigestKey{SchemaName: it.SchemaName, Digest: it.Digest}]
		enriched = append(enriched, model.DBSlowQueryTopItem{
			DBDiagSlowDigestItem: it,
			LatencySharePct:      sharePct,
			RiskTags:             model.EvaluateSlowDigestRiskTags(it),
			DeltaCountStar:       d.DeltaCountStar,
			DeltaTotalLatencyMs:  d.DeltaTotalLatencyMs,
			DeltaRowsExamined:    d.DeltaRowsExamined,
			DeltaFullScanCount:   d.DeltaFullScanCount,
			CounterResetDetected: d.CounterResetDetected,
		})
	}

	resp := model.DBSlowQueryTopResponse{
		ResourceID:        state.Target.ResourceID,
		ResourceName:      state.Live.ResourceName,
		TargetGeneration:  state.Target.TargetGeneration,
		Engine:            state.Target.Engine,
		ServerFlavor:      collectRes.Server.Flavor,
		ServerVersion:     collectRes.Server.Version,
		CapturedAt:        capturedAt,
		CapabilityStatus:  collectRes.SlowDigests.Status,
		SortBy:            normSort,
		SchemaFilter:      trimmedSchema,
		Limit:             limit,
		TotalLatencyMs:    totalLatency,
		TotalExecutions:   totalExecs,
		FullScanDigests:   fullScanDigests,
		Items:             enriched,
		SnapshotPersisted: snapshotPersisted,
	}

	// Whole-instance digest detail protection matching GetOverview.
	if redacted {
		resp.DetailRedactedByScope = true
		resp.Items = []model.DBSlowQueryTopItem{}
	}
	return resp, nil
}

// GetSlowQueriesTrends returns chronological generation-isolated slow query
// delta buckets over the requested lookback window (1..168 hours, default 24).
func (s *DBDiagnosticsService) GetSlowQueriesTrends(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	hours int,
	digestFilter, schemaFilter string,
) (model.DBSlowQueryTrendsResponse, error) {
	if resourceID == 0 {
		return model.DBSlowQueryTrendsResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if hours <= 0 {
		hours = defaultSlowQueryTrendHours
	}
	if hours > maxSlowQueryTrendHours {
		hours = maxSlowQueryTrendHours
	}
	trimmedDigest := strings.TrimSpace(digestFilter)
	if len(trimmedDigest) > 64 {
		return model.DBSlowQueryTrendsResponse{}, fmt.Errorf("%w: digest filter must be at most 64 characters", ErrValidationFailed)
	}
	trimmedSchema := strings.TrimSpace(schemaFilter)
	if len(trimmedSchema) > 128 {
		return model.DBSlowQueryTrendsResponse{}, fmt.Errorf("%w: schema filter must be at most 128 characters", ErrValidationFailed)
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBSlowQueryTrendsResponse{}, err
	}
	if state == nil || state.OutOfScope {
		return model.DBSlowQueryTrendsResponse{}, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBSlowQueryTrendsResponse{}, err
	}

	redacted := !canViewWholeInstanceSessionDetail(actor)
	if redacted && (trimmedDigest != "" || trimmedSchema != "") {
		// Prevent scoped non-admin callers from probing specific digests/schemas.
		return model.DBSlowQueryTrendsResponse{
			ResourceID:            state.Target.ResourceID,
			TargetGeneration:      state.Target.TargetGeneration,
			Engine:                state.Target.Engine,
			Hours:                 hours,
			DigestFilter:          "",
			SchemaFilter:          "",
			DetailRedactedByScope: true,
			Points:                []model.DBSlowQueryTrendPoint{},
		}, nil
	}

	points := []model.DBSlowQueryTrendPoint{}
	if s.slowQueryRepo != nil {
		since := s.clock.Now().UTC().Add(-time.Duration(hours) * time.Hour)
		loaded, lErr := s.slowQueryRepo.ListSlowQueryTrends(
			ctx,
			state.Target.ResourceID,
			state.Target.TargetGeneration,
			since,
			trimmedDigest,
			trimmedSchema,
		)
		if lErr != nil {
			return model.DBSlowQueryTrendsResponse{}, lErr
		}
		if loaded != nil {
			points = loaded
		}
	}

	return model.DBSlowQueryTrendsResponse{
		ResourceID:            state.Target.ResourceID,
		TargetGeneration:      state.Target.TargetGeneration,
		Engine:                state.Target.Engine,
		Hours:                 hours,
		DigestFilter:          trimmedDigest,
		SchemaFilter:          trimmedSchema,
		DetailRedactedByScope: redacted,
		Points:                points,
	}, nil
}

// CreateSlowQueryIndexDraft validates a single-statement index-creation DDL
// against the bound diagnostic target's engine and atomically creates a draft
// managed_sql database_ddl ChangeRequest + pinned immutable lint precheck.
// It never auto-approves or auto-executes SQL.
func (s *DBDiagnosticsService) CreateSlowQueryIndexDraft(
	ctx context.Context,
	actor AuthenticatedUser,
	resourceID uint64,
	req model.DBSlowQueryDraftIndexRequest,
) (model.DBSlowQueryDraftIndexResponse, error) {
	var empty model.DBSlowQueryDraftIndexResponse
	if actor.ID == 0 || actor.Role == "viewer" {
		return empty, ErrDBRemediationForbidden
	}
	if resourceID == 0 {
		return empty, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if s.draftStore == nil {
		return empty, errors.New("managed SQL draft store is not configured")
	}

	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return empty, err
	}
	if state == nil || state.OutOfScope || !state.Target.Enabled || state.Live.Archived || state.Live.ResourceType != "database_instance" {
		return empty, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return empty, err
	}

	engine := strings.ToLower(strings.TrimSpace(state.Target.Engine))
	dbName := strings.TrimSpace(req.DatabaseName)
	schemaName := strings.TrimSpace(req.SchemaName)
	if engine == model.DBDiagEnginePostgreSQL {
		if schemaName == "" {
			return empty, fmt.Errorf("%w: schemaName is required for postgresql index drafts", ErrValidationFailed)
		}
		if isPGSystemSchema(schemaName) {
			return empty, fmt.Errorf("%w: system schemas cannot be targeted by index drafts", ErrValidationFailed)
		}
	} else {
		if schemaName != "" {
			return empty, fmt.Errorf("%w: schemaName must be empty for %s index drafts", ErrValidationFailed, engine)
		}
		if isMySQLSystemSchema(dbName) {
			return empty, fmt.Errorf("%w: system databases cannot be targeted by index drafts", ErrValidationFailed)
		}
	}

	sqlText := strings.TrimSpace(req.SQL)
	suggestedMode, vErr := validateSlowQueryIndexDDL(engine, dbName, schemaName, sqlText)
	if vErr != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, vErr)
	}

	policy := sqllint.DefaultEffectivePolicy()
	if s.auditRules != nil {
		var pErr error
		policy, pErr = s.auditRules.ResolveEffectivePolicy(ctx, state.Live.EnvironmentID)
		if pErr != nil {
			return empty, pErr
		}
	}
	lintRes, lErr := sqllint.LintWithPolicy(sqlLintDialectForExecEngine(engine), sqlText, policy)
	if lErr != nil {
		if errors.Is(lErr, sqllint.ErrInvalidInput) {
			return empty, fmt.Errorf("%w: %v", ErrValidationFailed, lErr)
		}
		return empty, lErr
	}
	if lintRes.StatementCount != 1 {
		return empty, fmt.Errorf("%w: index optimization draft must contain exactly 1 statement, got %d", ErrValidationFailed, lintRes.StatementCount)
	}
	findingsBytes, mErr := json.Marshal(toModelFindings(lintRes.Findings))
	if mErr != nil {
		return empty, fmt.Errorf("marshal lint findings: %w", mErr)
	}

	digestRef := strings.TrimSpace(req.Digest)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		if digestRef != "" {
			shortDigest := digestRef
			if runes := []rune(shortDigest); len(runes) > 12 {
				shortDigest = string(runes[:12])
			}
			title = fmt.Sprintf("Slow query index optimization (%s · %s)", dbName, shortDigest)
		} else {
			title = fmt.Sprintf("Slow query index optimization (%s)", dbName)
		}
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		if digestRef != "" {
			desc = fmt.Sprintf("Index optimization draft created from Top SQL slow digest %s targeting %s (%s).", digestRef, dbName, engine)
		} else {
			desc = fmt.Sprintf("Index optimization draft created from database slow query diagnostics targeting %s (%s).", dbName, engine)
		}
	}

	risk := strings.ToLower(strings.TrimSpace(req.RiskLevel))
	if risk == "" {
		if lintRes.HasCriticalFindings || lintRes.RiskLevel == sqllint.SeverityHigh {
			risk = model.ChangeRiskHigh
		} else {
			risk = model.ChangeRiskMedium
		}
	}

	tierCopy := tier
	resID := state.Target.ResourceID
	var extraChanges []model.AuditChange
	if digestRef != "" {
		extraChanges = append(extraChanges, model.AuditChange{
			Field:     "slowQuery.digest",
			Operation: model.AuditChangeAdd,
			After:     digestRef,
		})
	}

	var rollbackPlanPtr *string
	if trimmedRB := strings.TrimSpace(req.RollbackPlan); trimmedRB != "" {
		rollbackPlanPtr = &trimmedRB
	}

	chg, precheck, err := s.draftStore.CreateManagedSQLDraftWithPrecheck(ctx, ManagedSQLDraftCreateInput{
		Requester:        actor,
		TargetResourceID: resID,
		OwningTeamID:     req.OwningTeamID,
		Title:            title,
		Description:      desc,
		ChangeType:       model.ChangeTypeDatabaseDDL,
		RiskLevel:        risk,
		RollbackPlan:     rollbackPlanPtr,
		Precheck: AttachSQLPrecheckInput{
			Engine:                lintRes.Engine,
			TargetResourceID:      &resID,
			TargetEnvironmentTier: &tierCopy,
			DatabaseName:          dbName,
			SchemaName:            schemaName,
			SQLText:               sqlText,
			SQLSHA256:             lintRes.SQLSHA256,
			StatementCount:        lintRes.StatementCount,
			RiskLevel:             lintRes.RiskLevel,
			HasCriticalFindings:   lintRes.HasCriticalFindings,
			FindingsTruncated:     lintRes.FindingsTruncated,
			FindingsJSON:          findingsBytes,
			LiveCheckStatus:       model.LiveCheckStatusNotRequested,
		},
		EnforceMFA:        true,
		AuditEventType:    "change.sql_draft.created",
		ExtraAuditChanges: extraChanges,
		Now:               s.clock.Now().UTC(),
	})
	if err != nil {
		return empty, err
	}
	return model.DBSlowQueryDraftIndexResponse{
		Change:                 chg,
		Precheck:               precheck,
		ReviewPath:             fmt.Sprintf("/changes/%d", chg.ID),
		SuggestedExecutionMode: suggestedMode,
	}, nil
}

// validateSlowQueryIndexDDL verifies that rawSQL is strictly a single
// index-addition DDL statement compatible with the target engine's governed
// online DDL compiler (rejecting DML, DROP, TRUNCATE, and destructive ALTERs).
func validateSlowQueryIndexDDL(engine, databaseName, schemaName, rawSQL string) (string, error) {
	mode := model.SQLExecModeMySQLInplace
	switch engine {
	case model.DBDiagEnginePostgreSQL:
		mode = model.SQLExecModePGSafeDDL
	case model.DBDiagEngineTiDB:
		mode = model.SQLExecModeTiDBNative
	case model.DBDiagEngineMySQL:
		mode = model.SQLExecModeMySQLInplace
	default:
		return "", fmt.Errorf("unsupported engine %q", engine)
	}

	parsed, err := sqlexec.ParseDDLTarget(engine, mode, databaseName, schemaName, rawSQL)
	if err != nil {
		return "", fmt.Errorf("SQL must be a single governed index-creation DDL statement: %v", err)
	}
	if engine == model.DBDiagEnginePostgreSQL {
		if parsed.DDLSubKind != sqlexec.PGDDLSubCreateIndexConcurrent {
			return "", fmt.Errorf("PostgreSQL index drafts require CREATE [UNIQUE] INDEX CONCURRENTLY (got %q)", parsed.DDLSubKind)
		}
		return mode, nil
	}

	// For MySQL/Percona/MariaDB/TiDB, require strict DDL parsing of ALTER TABLE
	// / CREATE INDEX with strictly secondary ADD INDEX / ADD KEY clauses (rejecting
	// PRIMARY KEY rebuilds, partition mutations, and partial definitions).
	parser, pErr := sqlparser.New(sqlparser.Options{MySQLServerVersion: "8.0.40"})
	if pErr != nil {
		return "", fmt.Errorf("initialize SQL parser: %v", pErr)
	}
	stmt, parseErr := parser.ParseStrictDDL(rawSQL)
	if parseErr != nil {
		return "", fmt.Errorf("parse strict index DDL: %v", parseErr)
	}
	alter, ok := stmt.(*sqlparser.AlterTable)
	if !ok {
		return "", errors.New("index optimization draft requires ALTER TABLE ... ADD [UNIQUE|FULLTEXT] INDEX")
	}
	if alter.PartitionSpec != nil || alter.PartitionOption != nil {
		return "", errors.New("index optimization draft must not include partition changes")
	}
	addIdxCount := 0
	for _, opt := range alter.AlterOptions {
		switch typed := opt.(type) {
		case *sqlparser.AddIndexDefinition:
			if typed.IndexDefinition == nil || typed.IndexDefinition.Info == nil {
				return "", errors.New("index definition is incomplete")
			}
			if typed.IndexDefinition.Info.Type == sqlparser.IndexTypePrimary {
				return "", errors.New("PRIMARY KEY changes are not allowed in slow query index drafts")
			}
			if len(typed.IndexDefinition.Columns) == 0 {
				return "", errors.New("index definition must specify at least one column")
			}
			addIdxCount++
		case sqlparser.AlgorithmValue, *sqlparser.LockOption:
			continue
		default:
			return "", errors.New("index optimization draft may only contain ADD INDEX / ADD KEY clauses")
		}
	}
	if addIdxCount == 0 {
		return "", errors.New("index optimization draft must include at least one ADD INDEX / ADD KEY clause")
	}
	return mode, nil
}
