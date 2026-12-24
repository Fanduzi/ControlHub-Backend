package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const (
	dbLifecycleBlastRadiusDepth = 3
	dbLifecycleMaxEventsPerKind = 50
)

// DBTableLifecycleRepository queries per-table storage history, canonical DDL
// versions, and strictly scoped governance events for a single database table.
type DBTableLifecycleRepository interface {
	ListTableSizeSnapshots(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		databaseName, tableName string,
		since time.Time,
		limit int,
	) ([]model.DBTableSizeSnapshotRow, error)
	ListTableSchemaSnapshots(
		ctx context.Context,
		resourceID, targetGeneration uint64,
		databaseName, tableName string,
	) ([]model.DBTableSchemaSnapshotRow, error)
	ListScopedTableGovernanceEvents(
		ctx context.Context,
		resourceID uint64,
		databaseName, tableName string,
		since time.Time,
		limitPerKind int,
	) ([]model.DBTableLifecycleEvent, error)
	GetTeamNamesByOwnerIDs(ctx context.Context, ownerIDs []uint64) (map[uint64]string, error)
}

// DBTableLifecycleBlastRadiusAnalyzer is the consumer-owned seam over BlastRadiusService.
type DBTableLifecycleBlastRadiusAnalyzer interface {
	Analyze(ctx context.Context, rootID uint64, depth int) (*model.BlastRadiusResponse, error)
}

// WithTableLifecycleDeps attaches single-table lifecycle repository and blast-radius analyzer.
func (s *DBDiagnosticsService) WithTableLifecycleDeps(
	repo DBTableLifecycleRepository,
	blastRadius DBTableLifecycleBlastRadiusAnalyzer,
) *DBDiagnosticsService {
	if s != nil {
		s.lifecycleRepo = repo
		s.blastRadius = blastRadius
	}
	return s
}

// GetTableLifecycle serves GET /databases/{id}/tables/lifecycle with live
// AccessScope 404 isolation, fail-closed production MFA, optional human-only
// throttled refresh, storage & row curve, noise-filtered canonical DDL version
// history + adjacent unified diffs, chronologically sorted scoped governance
// events, and live-AccessScope-filtered upstream impacted services with
// redacted stubs.
func (s *DBDiagnosticsService) GetTableLifecycle(
	ctx context.Context,
	actor *AuthenticatedUser,
	resourceID uint64,
	rawQuery model.DBTableLifecycleQuery,
) (model.DBTableLifecycleResponse, error) {
	if resourceID == 0 {
		return model.DBTableLifecycleResponse{}, fmt.Errorf("%w: database id must be positive", ErrValidationFailed)
	}
	query, err := rawQuery.ValidateAndNormalize()
	if err != nil {
		return model.DBTableLifecycleResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	if s.lifecycleRepo == nil || s.workloadRepo == nil {
		return model.DBTableLifecycleResponse{}, errors.New("table lifecycle repository is not configured")
	}

	now := s.clock.Now().UTC().Truncate(time.Microsecond)
	since := now.Add(-time.Duration(query.Days) * 24 * time.Hour)

	// 1. Live AccessScope 404 isolation & fail-closed production MFA.
	live, err := s.workloadRepo.GetLiveResourceInfoWithScope(ctx, resourceID)
	if err != nil {
		return model.DBTableLifecycleResponse{}, err
	}
	if live == nil || live.ResourceType != string(model.ResourceTypeDatabaseInstance) {
		return model.DBTableLifecycleResponse{}, ErrDBDiagTargetNotFound
	}
	tier := strings.TrimSpace(live.EnvironmentTier)
	if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
		return model.DBTableLifecycleResponse{}, err
	}

	isPersonalToken := IsPersonalMachineContext(ctx)
	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		return model.DBTableLifecycleResponse{}, err
	}

	engine := strings.ToLower(strings.TrimSpace(live.ProfileEngine))
	if engine == "" {
		engine = model.DBDiagEngineMySQL
	}
	var targetGen uint64
	capStatus := model.DBHealthCapAvailable
	var capReason *string

	if state == nil || state.OutOfScope {
		if engine != model.DBDiagEngineMySQL && engine != model.DBDiagEngineTiDB && engine != model.DBDiagEnginePostgreSQL &&
			engine != "mariadb" && engine != "percona" {
			capStatus = model.DBHealthCapUnsupported
			capReason = healthStrPtr("Single-table lifecycle timeline supports MySQL, TiDB, and PostgreSQL targets.")
		} else {
			capStatus = model.DBHealthCapUnconfigured
			capReason = healthStrPtr("No database diagnostic target is bound; showing governance history and upstream blast radius only.")
		}
	} else {
		engine = state.Target.Engine
		targetGen = state.Target.TargetGeneration
		if !state.Target.Enabled {
			capStatus = model.DBHealthCapUnconfigured
			capReason = healthStrPtr("Database diagnostic target is disabled; showing persisted lifecycle history.")
		} else {
			drifted := state.Live.Archived ||
				state.Live.ResourceType != string(model.ResourceTypeDatabaseInstance) ||
				strings.TrimSpace(state.Live.ProfileHost) == "" ||
				state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
				!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
				state.Live.ProfilePort != state.Target.BoundPort
			if drifted {
				if query.Refresh && !isPersonalToken {
					return model.DBTableLifecycleResponse{}, ErrDBDiagTargetDrift
				}
				capStatus = model.DBHealthCapDrift
				capReason = healthStrPtr("Diagnostic target endpoint drifted from live CMDB profile.")
			} else if query.Refresh && !isPersonalToken && actor != nil && actor.ID > 0 {
				// Human-only throttled single-table live size + normalized DDL capture.
				resolvedDB, rErr := s.refreshSingleTableSnapshot(ctx, state, query.Database, query.Table, now)
				if rErr != nil {
					return model.DBTableLifecycleResponse{}, rErr
				}
				if query.Database == "" && resolvedDB != "" {
					query.Database = resolvedDB
				}
			}
		}
	}

	resolvedDatabase := query.Database
	var sizeRows []model.DBTableSizeSnapshotRow
	var schemaRows []model.DBTableSchemaSnapshotRow
	if targetGen > 0 {
		sizeRows, err = s.lifecycleRepo.ListTableSizeSnapshots(ctx, resourceID, targetGen, resolvedDatabase, query.Table, since, 300)
		if err != nil {
			return model.DBTableLifecycleResponse{}, err
		}
		if resolvedDatabase == "" && len(sizeRows) > 0 {
			resolvedDatabase = sizeRows[len(sizeRows)-1].DatabaseName
		}
		schemaRows, err = s.lifecycleRepo.ListTableSchemaSnapshots(ctx, resourceID, targetGen, resolvedDatabase, query.Table)
		if err != nil {
			return model.DBTableLifecycleResponse{}, err
		}
		if resolvedDatabase == "" && len(schemaRows) > 0 {
			resolvedDatabase = schemaRows[len(schemaRows)-1].DatabaseName
		}
	}

	// 2. Build storage curve & daily growth projection.
	storageSummary := buildTableStorageSummary(sizeRows)

	// 3. Build schema versions with adjacent unified line diffs (newest-first display order).
	schemaVersions, schemaEvents := buildTableSchemaVersionsAndEvents(schemaRows, since)

	// 4. Load strictly scoped governance events (sql_change, sql_rollout, maintenance_execution, disclosure_policy).
	govEvents, err := s.lifecycleRepo.ListScopedTableGovernanceEvents(ctx, resourceID, resolvedDatabase, query.Table, since, dbLifecycleMaxEventsPerKind)
	if err != nil {
		return model.DBTableLifecycleResponse{}, err
	}

	allowedEventTypes := make(map[string]struct{}, len(query.EventTypes))
	for _, et := range query.EventTypes {
		allowedEventTypes[et] = struct{}{}
	}
	allEvents := make([]model.DBTableLifecycleEvent, 0, len(schemaEvents)+len(govEvents))
	for _, ev := range schemaEvents {
		if len(allowedEventTypes) == 0 || hasEventType(allowedEventTypes, ev.EventType) {
			allEvents = append(allEvents, ev)
		}
	}
	for _, ev := range govEvents {
		if len(allowedEventTypes) == 0 || hasEventType(allowedEventTypes, ev.EventType) {
			allEvents = append(allEvents, ev)
		}
	}
	sort.Slice(allEvents, func(i, j int) bool {
		if !allEvents[i].OccurredAt.Equal(allEvents[j].OccurredAt) {
			return allEvents[i].OccurredAt.After(allEvents[j].OccurredAt)
		}
		return allEvents[i].ID > allEvents[j].ID
	})

	// 5. Load upstream impacted services via BlastRadiusService (depth 3) with live AccessScope stubs.
	upstreamServices, upstreamTruncated := s.loadLifecycleUpstreamServices(ctx, resourceID)

	resp := model.DBTableLifecycleResponse{
		ResourceID:                resourceID,
		ResourceName:              live.ResourceName,
		Engine:                    engine,
		TargetGeneration:          targetGen,
		DatabaseName:              resolvedDatabase,
		TableName:                 query.Table,
		Days:                      query.Days,
		CapabilityStatus:          capStatus,
		CapabilityReason:          capReason,
		StorageSummary:            storageSummary,
		SchemaVersions:            schemaVersions,
		Events:                    allEvents,
		UpstreamServices:          upstreamServices,
		UpstreamServicesTruncated: upstreamTruncated,
	}
	model.NormalizeDBTableLifecycleResponse(&resp)
	return resp, nil
}

func (s *DBDiagnosticsService) refreshSingleTableSnapshot(
	ctx context.Context,
	state *DBDiagTargetWithLiveState,
	databaseName, tableName string,
	now time.Time,
) (string, error) {
	hc := s.resolveHealthProfileCollector()
	if hc == nil || s.keyring == nil || s.healthProfileRepo == nil {
		return databaseName, nil
	}
	release, slotErr := s.reserveHealthRefreshSlot(state.Target.ResourceID, now)
	if slotErr != nil {
		return databaseName, slotErr
	}
	defer release()

	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
	if err != nil {
		return databaseName, errors.New("failed to decrypt diagnostic credential")
	}
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	timeout := dbDiagNonProdTimeout
	if tier == "" || tier == model.EnvironmentTierProduction {
		timeout = dbDiagProdTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
	capRes, collectErr := hc.CollectSingleTableSnapshot(probeCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin, databaseName, tableName)
	cancel()
	if collectErr != nil {
		switch {
		case errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch):
			return databaseName, ErrDBDiagTargetDrift
		case errors.Is(collectErr, dbdiag.ErrUnsupportedEngine):
			return databaseName, ErrDBDiagTargetUnsupported
		case errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged):
			return databaseName, ErrDBDiagCredentialOverprivileged
		default:
			return databaseName, ErrDBDiagUnreachable
		}
	}

	capturedAt := capRes.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = now
	}
	if capRes.SizeSample != nil {
		persisted, wErr := s.healthProfileRepo.RecordTableSizeSnapshotBatch(
			ctx,
			state.Target.ResourceID,
			state.Target.TargetGeneration,
			state.Target.Engine,
			capturedAt,
			[]dbdiag.RawTableSizeSample{*capRes.SizeSample},
		)
		if wErr != nil {
			return capRes.DatabaseName, wErr
		}
		if !persisted {
			return capRes.DatabaseName, ErrDBDiagTargetDrift
		}
	}
	if strings.TrimSpace(capRes.RawDDL) != "" {
		if canon, sha, nErr := dbdiag.NormalizeCanonicalDDL(state.Target.Engine, capRes.RawDDL); nErr == nil {
			_, _ = s.healthProfileRepo.RecordTableSchemaSnapshotsIfChanged(
				ctx,
				state.Target.ResourceID,
				state.Target.TargetGeneration,
				state.Target.Engine,
				capturedAt,
				[]TableSchemaCanonicalWrite{
					{
						DatabaseName:       capRes.DatabaseName,
						TableName:          capRes.TableName,
						CanonicalDDLSHA256: sha,
						CanonicalDDL:       canon,
					},
				},
			)
		}
	}
	return capRes.DatabaseName, nil
}

func buildTableStorageSummary(rows []model.DBTableSizeSnapshotRow) model.DBTableStorageSummary {
	series := make([]model.DBTableStoragePoint, 0, len(rows))
	for _, r := range rows {
		series = append(series, model.DBTableStoragePoint{
			CapturedAt:      r.CapturedAt.UTC(),
			DataBytes:       r.DataBytes,
			IndexBytes:      r.IndexBytes,
			FreeOrDeadBytes: r.FreeOrDeadBytes,
			EstimatedRows:   r.EstimatedRows,
			BloatRatioPct:   r.BloatRatioPct,
		})
	}
	sort.Slice(series, func(i, j int) bool {
		return series[i].CapturedAt.Before(series[j].CapturedAt)
	})

	out := model.DBTableStorageSummary{
		Series: series,
	}
	if len(series) > 0 {
		last := series[len(series)-1]
		d, ix, rowsCnt := last.DataBytes, last.IndexBytes, last.EstimatedRows
		out.CurrentDataBytes = &d
		out.CurrentIndexBytes = &ix
		out.CurrentFreeOrDeadBytes = last.FreeOrDeadBytes
		out.CurrentEstimatedRows = &rowsCnt
		out.CurrentBloatRatioPct = last.BloatRatioPct
		out.EstimatedDailyGrowthBytes = ComputeSingleTableDailyGrowthBytes(series)
	}
	return out
}

func buildTableSchemaVersionsAndEvents(
	rows []model.DBTableSchemaSnapshotRow,
	since time.Time,
) ([]model.DBTableSchemaVersion, []model.DBTableLifecycleEvent) {
	sorted := append([]model.DBTableSchemaSnapshotRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].VersionNumber != sorted[j].VersionNumber {
			return sorted[i].VersionNumber < sorted[j].VersionNumber
		}
		return sorted[i].ID < sorted[j].ID
	})

	versions := make([]model.DBTableSchemaVersion, 0, len(sorted))
	events := make([]model.DBTableLifecycleEvent, 0, len(sorted))
	schemaHref := "/databases/schema-diff"

	for i, row := range sorted {
		ver := model.DBTableSchemaVersion{
			ID:                 row.ID,
			VersionNumber:      row.VersionNumber,
			CapturedAt:         row.CapturedAt.UTC(),
			CanonicalDDLSHA256: row.CanonicalDDLSHA256,
			CanonicalDDL:       row.CanonicalDDL,
			DiffLines:          []model.DBTableSchemaDiffLine{},
		}
		if i > 0 {
			prev := sorted[i-1]
			prevVer := prev.VersionNumber
			ver.PreviousVersionNumber = &prevVer
			diffLines, added, removed := dbdiag.ComputeLineUnifiedDiff(prev.CanonicalDDL, row.CanonicalDDL, 3)
			ver.DiffLines = diffLines
			ver.AddedLines = added
			ver.RemovedLines = removed
		}
		versions = append(versions, ver)

		if !row.CapturedAt.Before(since) {
			verNum := row.VersionNumber
			title := fmt.Sprintf("Schema v%d captured", row.VersionNumber)
			summary := "Baseline canonical CREATE TABLE DDL captured (volatile options excluded)."
			if ver.PreviousVersionNumber != nil {
				title = fmt.Sprintf("Schema v%d (+%d / -%d lines)", row.VersionNumber, ver.AddedLines, ver.RemovedLines)
				summary = "Normalized DDL changed (volatile AUTO_INCREMENT excluded)."
			}
			hrefCopy := schemaHref
			events = append(events, model.DBTableLifecycleEvent{
				ID:                  fmt.Sprintf("schema_change:%d", row.ID),
				EventType:           model.DBLifecycleEventSchemaChange,
				OccurredAt:          row.CapturedAt.UTC(),
				Title:               title,
				Status:              "captured",
				Summary:             summary,
				Href:                &hrefCopy,
				SchemaVersionNumber: &verNum,
			})
		}
	}

	// Present schemaVersions newest-first for UI convenience.
	for i, j := 0, len(versions)-1; i < j; i, j = i+1, j-1 {
		versions[i], versions[j] = versions[j], versions[i]
	}
	return versions, events
}

func (s *DBDiagnosticsService) loadLifecycleUpstreamServices(
	ctx context.Context,
	resourceID uint64,
) ([]model.DBTableUpstreamService, bool) {
	if s.blastRadius == nil {
		return []model.DBTableUpstreamService{}, false
	}
	br, err := s.blastRadius.Analyze(ctx, resourceID, dbLifecycleBlastRadiusDepth)
	if err != nil || br == nil {
		return []model.DBTableUpstreamService{}, false
	}

	// Collect visible owner IDs to look up team display names cleanly.
	ownerIDs := make([]uint64, 0)
	seenOwners := make(map[uint64]struct{})
	for _, node := range br.Nodes {
		if node.ID == resourceID || node.Restricted || node.ResourceType != model.ResourceTypeService {
			continue
		}
		if node.OwnerID > 0 {
			if _, ok := seenOwners[node.OwnerID]; !ok {
				seenOwners[node.OwnerID] = struct{}{}
				ownerIDs = append(ownerIDs, node.OwnerID)
			}
		}
	}
	teamNames := map[uint64]string{}
	if len(ownerIDs) > 0 && s.lifecycleRepo != nil {
		if loaded, tErr := s.lifecycleRepo.GetTeamNamesByOwnerIDs(ctx, ownerIDs); tErr == nil && loaded != nil {
			teamNames = loaded
		}
	}

	out := make([]model.DBTableUpstreamService, 0)
	for _, node := range br.Nodes {
		if node.ID == resourceID {
			continue
		}
		if node.Restricted {
			// Emit redacted stub ONLY for restricted upstream service nodes (or unknown-scope upstream dependencies).
			if node.ResourceType == model.ResourceTypeService {
				out = append(out, model.DBTableUpstreamService{
					ResourceID:  node.ID,
					HopDistance: node.Hop,
					Restricted:  true,
				})
			}
			continue
		}
		if node.ResourceType != model.ResourceTypeService {
			continue
		}
		disp := strings.TrimSpace(node.DisplayName)
		if disp == "" {
			disp = node.Name
		}
		rt := string(node.ResourceType)
		envSlug := node.EnvironmentSlug
		var teamPtr *string
		if tn, ok := teamNames[node.OwnerID]; ok && strings.TrimSpace(tn) != "" {
			tCopy := tn
			teamPtr = &tCopy
		}
		out = append(out, model.DBTableUpstreamService{
			ResourceID:      node.ID,
			DisplayName:     &disp,
			ResourceType:    &rt,
			EnvironmentSlug: &envSlug,
			OwningTeamName:  teamPtr,
			HopDistance:     node.Hop,
			Restricted:      false,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].HopDistance != out[j].HopDistance {
			return out[i].HopDistance < out[j].HopDistance
		}
		return out[i].ResourceID < out[j].ResourceID
	})
	return out, br.Truncated || br.ScopeTruncated
}

func hasEventType(set map[string]struct{}, et string) bool {
	_, ok := set[et]
	return ok
}
