package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type discoveryRunRecordInput struct {
	Rows                    []service.IngestionRow
	SeenResourceIDs         []uint64
	ActorUserID             uint64
	ActorMachinePrincipalID uint64
	ReviewedFingerprint     string
	CollectorEntry          *model.CollectorScanLedgerEntry
	CreatedCount            int
	UpdatedCount            int
	OmittedCount            int
	SkippedCount            int
	StartedAt               time.Time
	CompletedAt             time.Time
}

func hasAnyIngestionDiff(d service.IngestionDiff) bool {
	return len(d.Fields) > 0 || len(d.Profile) > 0 || len(d.Observed) > 0 ||
		len(d.Relations.Added) > 0 || len(d.Relations.Removed) > 0
}

func inferDiscoveryRunSource(rows []service.IngestionRow, collectorEntry *model.CollectorScanLedgerEntry) string {
	if collectorEntry == nil {
		return model.DiscoveryRunSourceManual
	}
	if strings.HasPrefix(collectorEntry.CollectorScanID, "k8s:") {
		return model.DiscoveryRunSourceK8s
	}
	if strings.HasPrefix(collectorEntry.CollectorScanID, "host:") {
		return model.DiscoveryRunSourceHost
	}
	if strings.HasPrefix(collectorEntry.CollectorScanID, "cloud:") {
		return model.DiscoveryRunSourceCloud
	}
	for _, r := range rows {
		for _, ext := range r.ExternalIdentifiers {
			sys := strings.ToLower(strings.TrimSpace(ext.System))
			if strings.HasPrefix(sys, "k8s-") {
				return model.DiscoveryRunSourceK8s
			}
			if strings.HasPrefix(sys, "host-") {
				return model.DiscoveryRunSourceHost
			}
			if strings.HasPrefix(sys, "aws-") || strings.HasPrefix(sys, "aliyun-") || strings.HasPrefix(sys, "tencent-") || strings.HasPrefix(sys, "cloud-") {
				return model.DiscoveryRunSourceCloud
			}
		}
		for _, obs := range r.ObservedValues {
			src := strings.ToLower(strings.TrimSpace(obs.Source))
			if strings.Contains(src, "k8s") {
				return model.DiscoveryRunSourceK8s
			}
			if strings.Contains(src, "host") {
				return model.DiscoveryRunSourceHost
			}
			if strings.Contains(src, "cloud") {
				return model.DiscoveryRunSourceCloud
			}
		}
	}
	return model.DiscoveryRunSourceCollector
}

func uniformIngestionEnvironmentID(rows []service.IngestionRow) *uint64 {
	var envID uint64
	for _, r := range rows {
		if r.EnvironmentID == 0 {
			return nil
		}
		if envID == 0 {
			envID = r.EnvironmentID
		} else if envID != r.EnvironmentID {
			return nil
		}
	}
	if envID == 0 {
		return nil
	}
	return &envID
}

func insertDiscoveryRunTx(ctx context.Context, tx *sql.Tx, in discoveryRunRecordInput) (string, string, error) {
	batchScanID := ""
	var scanResultArg any
	status := model.DiscoveryRunStatusCompleted
	var principalArg, actorArg any

	if in.CollectorEntry != nil {
		batchScanID = in.CollectorEntry.CollectorScanID
		scanResultArg = string(in.CollectorEntry.Result)
		switch in.CollectorEntry.Result {
		case model.CollectorScanResultIncomplete:
			status = model.DiscoveryRunStatusPartial
		case model.CollectorScanResultFailed:
			status = model.DiscoveryRunStatusFailed
		default:
			status = model.DiscoveryRunStatusCompleted
		}
		if in.ActorMachinePrincipalID > 0 {
			principalArg = in.ActorMachinePrincipalID
		}
	} else {
		fp := strings.TrimSpace(in.ReviewedFingerprint)
		if len(fp) > 16 {
			fp = fp[:16]
		}
		batchScanID = fmt.Sprintf("manual:%s:%d", fp, in.CompletedAt.UnixNano())
		if len(batchScanID) > service.MaxCollectorScanIDBytes {
			batchScanID = batchScanID[:service.MaxCollectorScanIDBytes]
		}
		if in.ActorUserID > 0 {
			actorArg = in.ActorUserID
		}
	}

	source := inferDiscoveryRunSource(in.Rows, in.CollectorEntry)
	envID := uniformIngestionEnvironmentID(in.Rows)
	res, err := tx.ExecContext(ctx, `
		insert into discovery_runs (
			batch_scan_id, source, machine_principal_id, actor_user_id, environment_id,
			collector_scan_result, status,
			discovered_count, created_count, updated_count, omitted_count, skipped_count,
			started_at, completed_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, batchScanID, source, principalArg, actorArg, nullableUint64Ptr(envID),
		scanResultArg, status,
		len(in.Rows), in.CreatedCount, in.UpdatedCount, in.OmittedCount, in.SkippedCount,
		in.StartedAt.UTC(), in.CompletedAt.UTC())
	if err != nil {
		return "", "", fmt.Errorf("insert discovery run projection: %w", err)
	}
	runID64, err := res.LastInsertId()
	if err != nil {
		return "", "", fmt.Errorf("discovery run last insert id: %w", err)
	}
	runID := uint64(runID64)

	seenIDs := append([]uint64(nil), in.SeenResourceIDs...)
	slices.Sort(seenIDs)
	seenIDs = slices.Compact(seenIDs)
	for _, resID := range seenIDs {
		if resID == 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			insert ignore into discovery_run_resources (discovery_run_id, resource_id)
			values (?, ?)
		`, runID, resID); err != nil {
			return "", "", fmt.Errorf("insert discovery run resource %d: %w", resID, err)
		}
	}
	return source, status, nil
}

// DiscoveryRunRepository serves scoped read-only queries for GET /ops/discovery-runs.
type DiscoveryRunRepository struct {
	db *sql.DB
}

// NewDiscoveryRunRepository constructs a MySQL-backed DiscoveryRunRepository.
func NewDiscoveryRunRepository(db *sql.DB) *DiscoveryRunRepository {
	return &DiscoveryRunRepository{db: db}
}

// ListDiscoveryRuns returns paginated discovery/ingestion runs strictly filtered
// by the caller's live AccessScope.
func (r *DiscoveryRunRepository) ListDiscoveryRuns(ctx context.Context, q model.DiscoveryRunListQuery) (model.DiscoveryRunListResponse, error) {
	scope, hasScope := model.AccessScopeFromContext(ctx)
	restricted := hasScope && scope.IsRestricted()

	if q.EnvironmentID != nil {
		if restricted && !scope.MayAllowScopeDimensions(q.EnvironmentID, nil) {
			return model.DiscoveryRunListResponse{}, service.ErrEnvironmentNotFound
		}
		var one int
		if err := r.db.QueryRowContext(ctx, `select 1 from environments where id = ?`, *q.EnvironmentID).Scan(&one); err != nil {
			if err == sql.ErrNoRows {
				return model.DiscoveryRunListResponse{}, service.ErrEnvironmentNotFound
			}
			return model.DiscoveryRunListResponse{}, fmt.Errorf("verify environment filter: %w", err)
		}
	}

	where := []string{"1 = 1"}
	args := make([]any, 0, 8)
	if q.Source != "" {
		where = append(where, "dr.source = ?")
		args = append(args, q.Source)
	}
	if q.Status != "" {
		where = append(where, "dr.status = ?")
		args = append(args, q.Status)
	}
	if q.EnvironmentID != nil {
		where = append(where, "dr.environment_id = ?")
		args = append(args, *q.EnvironmentID)
	}
	if restricted {
		scopeSQL, scopeArgs := discoveryRunScopePredicate(scope)
		where = append(where, "("+scopeSQL+")")
		args = append(args, scopeArgs...)
	}

	whereClause := strings.Join(where, " and ")
	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) from discovery_runs dr where `+whereClause, args...).Scan(&total); err != nil {
		return model.DiscoveryRunListResponse{}, fmt.Errorf("count discovery runs: %w", err)
	}

	offset := (q.Page - 1) * q.PageSize
	queryArgs := append(append([]any(nil), args...), q.PageSize, offset)
	rows, err := r.db.QueryContext(ctx, `
		select dr.id, dr.batch_scan_id, dr.source,
		       coalesce(mp.name, u.display_name, ''),
		       dr.machine_principal_id, dr.environment_id, e.name,
		       dr.collector_scan_result, dr.status,
		       dr.discovered_count, dr.created_count, dr.updated_count, dr.omitted_count, dr.skipped_count,
		       dr.started_at, dr.completed_at
		from discovery_runs dr
		left join machine_principals mp on mp.id = dr.machine_principal_id
		left join users u on u.id = dr.actor_user_id
		left join environments e on e.id = dr.environment_id
		where `+whereClause+`
		order by dr.completed_at desc, dr.id desc
		limit ? offset ?
	`, queryArgs...)
	if err != nil {
		return model.DiscoveryRunListResponse{}, fmt.Errorf("list discovery runs: %w", err)
	}
	defer rows.Close()

	items := make([]model.DiscoveryRun, 0)
	for rows.Next() {
		var (
			item        model.DiscoveryRun
			principalID sql.Null[uint64]
			envID       sql.Null[uint64]
			envName     sql.NullString
			scanResult  sql.NullString
		)
		if err := rows.Scan(
			&item.ID, &item.BatchScanID, &item.Source,
			&item.PrincipalName,
			&principalID, &envID, &envName,
			&scanResult, &item.Status,
			&item.DiscoveredCount, &item.CreatedCount, &item.UpdatedCount, &item.OmittedCount, &item.SkippedCount,
			&item.StartedAt, &item.CompletedAt,
		); err != nil {
			return model.DiscoveryRunListResponse{}, fmt.Errorf("scan discovery run: %w", err)
		}
		item.MachinePrincipalID = nullUint64ToPtr(principalID)
		item.EnvironmentID = nullUint64ToPtr(envID)
		item.EnvironmentName = nullStringToPtr(envName)
		item.CollectorScanResult = nullStringToPtr(scanResult)
		item.StartedAt = item.StartedAt.UTC()
		item.CompletedAt = item.CompletedAt.UTC()
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return model.DiscoveryRunListResponse{}, fmt.Errorf("iterate discovery runs: %w", err)
	}
	return model.DiscoveryRunListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(q.Page, q.PageSize, total),
	}, nil
}

// discoveryRunScopePredicate enforces fail-closed live AccessScope on
// discovery_runs: every resource recorded in discovery_run_resources must stay
// within the caller's live AccessScope (universal containment) and any recorded
// non-NULL dr.environment_id must be allowed by the caller's scope.
func discoveryRunScopePredicate(scope model.AccessScope) (string, []any) {
	if scope.DenyAll || len(scope.Rules) == 0 {
		return "1 = 0", nil
	}
	resPred, resArgs, applied := scope.ResourceSQLPredicate("r")
	if !applied || resPred == "1 = 0" {
		return "1 = 0", nil
	}
	resPred2, resArgs2, _ := scope.ResourceSQLPredicate("r2")

	var (
		envOnlyIDs        []uint64
		allowedEnvIDs     []uint64
		hasAnyEnvWildcard bool
		seenEnvOnly       = map[uint64]struct{}{}
		seenAllowedEnv    = map[uint64]struct{}{}
	)
	for _, r := range scope.Rules {
		if r.EnvironmentID == nil {
			hasAnyEnvWildcard = true
			continue
		}
		if *r.EnvironmentID > 0 {
			if _, ok := seenAllowedEnv[*r.EnvironmentID]; !ok {
				seenAllowedEnv[*r.EnvironmentID] = struct{}{}
				allowedEnvIDs = append(allowedEnvIDs, *r.EnvironmentID)
			}
			if r.OwnerID == nil {
				if _, ok := seenEnvOnly[*r.EnvironmentID]; !ok {
					seenEnvOnly[*r.EnvironmentID] = struct{}{}
					envOnlyIDs = append(envOnlyIDs, *r.EnvironmentID)
				}
			}
		}
	}

	var positiveBranches []string
	var args []any

	// Uniform single-environment runs matching an env-only rule (also covers empty scans and owner_id=0 discovered CIs).
	if len(envOnlyIDs) > 0 {
		placeholders := make([]string, len(envOnlyIDs))
		for i, id := range envOnlyIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		positiveBranches = append(positiveBranches, "dr.environment_id in ("+strings.Join(placeholders, ",")+")")
	}

	// Runs touching at least one in-scope resource whose recorded dr.environment_id (when non-NULL) is allowed.
	existsClause := "exists (select 1 from discovery_run_resources drr join resources r on r.id = drr.resource_id where drr.discovery_run_id = dr.id and (" + resPred + "))"
	if hasAnyEnvWildcard {
		positiveBranches = append(positiveBranches, existsClause)
		args = append(args, resArgs...)
	} else if len(allowedEnvIDs) > 0 {
		placeholders := make([]string, len(allowedEnvIDs))
		for i, id := range allowedEnvIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		positiveBranches = append(positiveBranches,
			"((dr.environment_id is null or dr.environment_id in ("+strings.Join(placeholders, ",")+")) and "+existsClause+")",
		)
		args = append(args, resArgs...)
	}

	if len(positiveBranches) == 0 {
		return "1 = 0", nil
	}

	// Universal fail-closed containment: hide any run that touched an out-of-scope resource.
	containment := "not exists (select 1 from discovery_run_resources drr2 join resources r2 on r2.id = drr2.resource_id where drr2.discovery_run_id = dr.id and not coalesce((" + resPred2 + "), 0))"
	args = append(args, resArgs2...)

	return "((" + strings.Join(positiveBranches, " or ") + ") and " + containment + ")", args
}
