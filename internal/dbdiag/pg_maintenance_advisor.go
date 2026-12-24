package dbdiag

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// RawPGTableMaintenance holds raw read-only statistics from pg_stat_user_tables
// before deterministic severity classification and SQL generation.
type RawPGTableMaintenance struct {
	SchemaName            string
	TableName             string
	LiveTuples            uint64
	DeadTuples            uint64
	TableSizeBytes        uint64
	SeqScan               uint64
	IdxScan               uint64
	LastVacuumAt          *time.Time
	LastAutovacuumAt      *time.Time
	LastAnalyzeAt         *time.Time
	HasPrimaryOrUniqueKey bool
}

// RawPGXIDHealth holds raw read-only cluster-wide XID/MultiXact age metrics and
// top per-table freeze-age rows before deterministic classification.
type RawPGXIDHealth struct {
	XIDAge             uint64
	XIDFreezeMaxAge    uint64
	MXIDAge            uint64
	MXIDFreezeMaxAge   uint64
	TopFreezeAgeTables []model.DBDiagPGFreezeAgeTableItem
}

// RawPGUnusedIndex holds raw read-only statistics from pg_stat_user_indexes
// joined with pg_index, pg_class, and pg_constraint.
type RawPGUnusedIndex struct {
	SchemaName     string
	TableName      string
	IndexName      string
	IndexSizeBytes uint64
	IdxScan        uint64
	IsUnique       bool
	IsPrimary      bool
	IsPartition    bool
}

// RawPGSeqScanHotspot holds raw read-only sequential-scan statistics from
// pg_stat_user_tables.
type RawPGSeqScanHotspot struct {
	SchemaName     string
	TableName      string
	LiveTuples     uint64
	SeqScan        uint64
	IdxScan        uint64
	TableSizeBytes uint64
}

// PGMaintenanceAdvisorResult carries the bounded catalog snapshot collected from
// a live PostgreSQL diagnostic target.
type PGMaintenanceAdvisorResult struct {
	CollectedAt         time.Time
	CatalogDatabase     string
	TrackCountsDisabled bool
	Tables              []RawPGTableMaintenance
	UnusedIndexes       []RawPGUnusedIndex
	SeqScanHotspots     []RawPGSeqScanHotspot
	XIDHealth           *RawPGXIDHealth
	IdleInTx            *model.PGIdleInTxSummary
}

const (
	pgTrackCountsQuery = `SELECT pg_catalog.current_setting('track_counts')`

	pgTableMaintenanceQuery = `
		SELECT COALESCE(s.schemaname::text, ''),
		       COALESCE(s.relname::text, ''),
		       GREATEST(COALESCE(s.n_live_tup, 0), 0)::bigint,
		       GREATEST(COALESCE(s.n_dead_tup, 0), 0)::bigint,
		       GREATEST(COALESCE(pg_catalog.pg_total_relation_size(s.relid), 0), 0)::bigint,
		       GREATEST(COALESCE(s.seq_scan, 0), 0)::bigint,
		       GREATEST(COALESCE(s.idx_scan, 0), 0)::bigint,
		       s.last_vacuum,
		       s.last_autovacuum,
		       GREATEST(s.last_analyze, s.last_autoanalyze),
		       EXISTS (
		           SELECT 1
		           FROM pg_catalog.pg_index i
		           WHERE i.indrelid = s.relid
		             AND i.indisvalid
		             AND i.indisready
		             AND i.indpred IS NULL
		             AND (
		                 i.indisprimary
		                 OR (
		                     i.indisunique
		                     AND i.indnatts > 0
		                     AND NOT EXISTS (
		                         SELECT 1
		                         FROM unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
		                         LEFT JOIN pg_catalog.pg_attribute a
		                           ON a.attrelid = i.indrelid AND a.attnum = k.attnum
		                         WHERE k.ord <= i.indnkeyatts
		                           AND (k.attnum <= 0 OR a.attnum IS NULL OR NOT a.attnotnull OR a.attisdropped)
		                     )
		                 )
		             )
		       )
		FROM pg_catalog.pg_stat_user_tables s
		WHERE COALESCE(s.schemaname::text, '') NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(COALESCE(s.schemaname::text, ''), 'pg_toast')
		  AND NOT pg_catalog.starts_with(COALESCE(s.schemaname::text, ''), 'pg_temp')
		ORDER BY
		    CASE
		        WHEN GREATEST(COALESCE(s.n_live_tup, 0), 0)::numeric + GREATEST(COALESCE(s.n_dead_tup, 0), 0)::numeric > 0
		            THEN pg_catalog.round(
		                (GREATEST(COALESCE(s.n_dead_tup, 0), 0)::numeric * 100) /
		                (GREATEST(COALESCE(s.n_live_tup, 0), 0)::numeric + GREATEST(COALESCE(s.n_dead_tup, 0), 0)::numeric),
		                2
		            )
		        ELSE 0::numeric
		    END DESC,
		    GREATEST(COALESCE(s.n_dead_tup, 0), 0) DESC,
		    GREATEST(COALESCE(pg_catalog.pg_total_relation_size(s.relid), 0), 0) DESC,
		    COALESCE(s.schemaname::text, '') COLLATE "C" ASC,
		    COALESCE(s.relname::text, '') COLLATE "C" ASC
		LIMIT $1
	`

	pgUnusedIndexesQuery = `
		SELECT COALESCE(s.schemaname::text, ''),
		       COALESCE(s.relname::text, ''),
		       COALESCE(s.indexrelname::text, ''),
		       GREATEST(COALESCE(pg_catalog.pg_relation_size(s.indexrelid), 0), 0)::bigint,
		       GREATEST(COALESCE(s.idx_scan, 0), 0)::bigint,
		       COALESCE(i.indisunique, false),
		       COALESCE(i.indisprimary, false),
		       COALESCE(ic.relispartition, false)
		FROM pg_catalog.pg_stat_user_indexes s
		JOIN pg_catalog.pg_index i ON i.indexrelid = s.indexrelid
		JOIN pg_catalog.pg_class ic ON ic.oid = s.indexrelid
		WHERE COALESCE(s.idx_scan, 0) = 0
		  AND NOT COALESCE(i.indisprimary, false)
		  AND NOT COALESCE(i.indisunique, false)
		  AND NOT COALESCE(ic.relispartition, false)
		  AND NOT EXISTS (
		      SELECT 1
		      FROM pg_catalog.pg_constraint c
		      WHERE c.conindid = i.indexrelid
		  )
		  AND COALESCE(s.schemaname::text, '') NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(COALESCE(s.schemaname::text, ''), 'pg_toast')
		  AND NOT pg_catalog.starts_with(COALESCE(s.schemaname::text, ''), 'pg_temp')
		ORDER BY GREATEST(COALESCE(pg_catalog.pg_relation_size(s.indexrelid), 0), 0) DESC,
		         COALESCE(s.schemaname::text, '') COLLATE "C" ASC,
		         COALESCE(s.relname::text, '') COLLATE "C" ASC,
		         COALESCE(s.indexrelname::text, '') COLLATE "C" ASC
		LIMIT $1
	`

	pgSeqScanHotspotsQuery = `
		SELECT COALESCE(s.schemaname::text, ''),
		       COALESCE(s.relname::text, ''),
		       GREATEST(COALESCE(s.n_live_tup, 0), 0)::bigint,
		       GREATEST(COALESCE(s.seq_scan, 0), 0)::bigint,
		       GREATEST(COALESCE(s.idx_scan, 0), 0)::bigint,
		       GREATEST(COALESCE(pg_catalog.pg_total_relation_size(s.relid), 0), 0)::bigint
		FROM pg_catalog.pg_stat_user_tables s
		WHERE GREATEST(COALESCE(s.seq_scan, 0), 0) > 100
		  AND GREATEST(COALESCE(s.n_live_tup, 0), 0) >= 10000
		  AND GREATEST(COALESCE(s.seq_scan, 0), 0)::numeric > GREATEST(COALESCE(s.idx_scan, 0), 0)::numeric * 3
		  AND COALESCE(s.schemaname::text, '') NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(COALESCE(s.schemaname::text, ''), 'pg_toast')
		  AND NOT pg_catalog.starts_with(COALESCE(s.schemaname::text, ''), 'pg_temp')
		ORDER BY GREATEST(COALESCE(s.seq_scan, 0), 0) DESC,
		         GREATEST(COALESCE(s.n_live_tup, 0), 0) DESC,
		         COALESCE(s.schemaname::text, '') COLLATE "C" ASC,
		         COALESCE(s.relname::text, '') COLLATE "C" ASC
		LIMIT $1
	`
)

// CollectPGMaintenanceAdvisor dispatches the PostgreSQL maintenance & index
// advisor probe to the hardened PostgreSQL collector.
func (m *MultiEngineCollector) CollectPGMaintenanceAdvisor(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (PGMaintenanceAdvisorResult, error) {
	return m.pg.CollectPGMaintenanceAdvisor(ctx, rawDSN, policy, pin)
}

// CollectPGMaintenanceAdvisor opens a host/port-pinned read-only PostgreSQL
// connection (default_transaction_read_only=on, statement_timeout<=5s) and
// executes strictly read-only catalog queries against pg_stat_user_tables,
// pg_stat_user_indexes, pg_index, pg_class, and pg_constraint after verifying
// current_setting('track_counts'). It NEVER reads user table rows or
// pg_stat_activity.query / pg_stat_statements.query text.
func (c *PGCollector) CollectPGMaintenanceAdvisor(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (PGMaintenanceAdvisorResult, error) {
	now := c.now().UTC()
	conn, err := c.openConn(ctx, rawDSN, policy, &pin, true)
	if err != nil {
		return PGMaintenanceAdvisorResult{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	privs, pErr := InspectPGPrivileges(ctx, conn)
	if pErr != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction {
		assessment := EvaluatePGPrivilegeAssessment(privs, model.DBDiagCredKindDiagnosticRO)
		if assessment.Overprivileged || assessment.Indeterminate {
			return PGMaintenanceAdvisorResult{}, ErrCredentialOverprivileged
		}
	}
	hasStatsRole := privs.HasReadAllStats || privs.HasMonitor || privs.RolSuper

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SET LOCAL default_transaction_read_only = on`); err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	catalogDatabase, err := collectPGCurrentDatabaseTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	trackCountsOn, err := collectPGTrackCountsEnabledTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	tables, err := collectPGTableMaintenanceTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	unusedIndexes := []RawPGUnusedIndex{}
	seqScanHotspots := []RawPGSeqScanHotspot{}
	if trackCountsOn {
		unusedIndexes, err = collectPGUnusedIndexesTx(ctx, tx)
		if err != nil || ctx.Err() != nil {
			return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
		}
		seqScanHotspots, err = collectPGSeqScanHotspotsTx(ctx, tx)
		if err != nil || ctx.Err() != nil {
			return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
		}
	}

	xidHealth, err := collectPGXIDHealthTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	idleInTx, err := collectPGIdleInTxTx(ctx, tx, hasStatsRole)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	return PGMaintenanceAdvisorResult{
		CollectedAt:         now,
		CatalogDatabase:     catalogDatabase,
		TrackCountsDisabled: !trackCountsOn,
		Tables:              tables,
		UnusedIndexes:       unusedIndexes,
		SeqScanHotspots:     seqScanHotspots,
		XIDHealth:           xidHealth,
		IdleInTx:            idleInTx,
	}, nil
}

func collectPGCurrentDatabaseTx(ctx context.Context, tx pgx.Tx) (string, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	var dbName string
	if err := sub.QueryRow(ctx, `SELECT pg_catalog.current_database()`).Scan(&dbName); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return "", err
		}
		return "", nil
	}
	if err := sub.Commit(ctx); err != nil {
		return "", err
	}
	return sanitizeBoundedText(dbName, maxSanitizedFieldLength), nil
}

func collectPGTrackCountsEnabledTx(ctx context.Context, tx pgx.Tx) (bool, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	var setting string
	if err := sub.QueryRow(ctx, pgTrackCountsQuery).Scan(&setting); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return false, err
		}
		if isPGPermissionDenied(err) {
			return false, nil
		}
		return false, err
	}
	if err := sub.Commit(ctx); err != nil {
		return false, err
	}
	return strings.ToLower(strings.TrimSpace(setting)) == "on", nil
}

func collectPGTableMaintenanceTx(ctx context.Context, tx pgx.Tx) ([]RawPGTableMaintenance, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, pgTableMaintenanceQuery, model.PGAdvisorMaxTables)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, err
		}
		if isPGPermissionDenied(err) {
			return []RawPGTableMaintenance{}, nil
		}
		return nil, err
	}
	defer rows.Close()

	out := make([]RawPGTableMaintenance, 0, model.PGAdvisorMaxTables)
	for rows.Next() {
		var (
			schemaName, tableName                string
			live, dead, sizeBytes, seqSc, idxSc  int64
			lastVac, lastAutoVac, lastAnalyzeVal sql.NullTime
			hasPKOrUnique                        bool
		)
		if scanErr := rows.Scan(
			&schemaName, &tableName,
			&live, &dead, &sizeBytes, &seqSc, &idxSc,
			&lastVac, &lastAutoVac, &lastAnalyzeVal,
			&hasPKOrUnique,
		); scanErr != nil {
			return nil, scanErr
		}
		item := RawPGTableMaintenance{
			SchemaName:            clampPGIdentLen(schemaName),
			TableName:             clampPGIdentLen(tableName),
			LiveTuples:            nonNegUint64(live),
			DeadTuples:            nonNegUint64(dead),
			TableSizeBytes:        nonNegUint64(sizeBytes),
			SeqScan:               nonNegUint64(seqSc),
			IdxScan:               nonNegUint64(idxSc),
			HasPrimaryOrUniqueKey: hasPKOrUnique,
		}
		if lastVac.Valid {
			ts := lastVac.Time.UTC()
			item.LastVacuumAt = &ts
		}
		if lastAutoVac.Valid {
			ts := lastAutoVac.Time.UTC()
			item.LastAutovacuumAt = &ts
		}
		if lastAnalyzeVal.Valid {
			ts := lastAnalyzeVal.Time.UTC()
			item.LastAnalyzeAt = &ts
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func collectPGUnusedIndexesTx(ctx context.Context, tx pgx.Tx) ([]RawPGUnusedIndex, error) {
	out, _, err := collectPGUnusedIndexesWithCheckTx(ctx, tx)
	return out, err
}

func collectPGUnusedIndexesWithCheckTx(ctx context.Context, tx pgx.Tx) ([]RawPGUnusedIndex, model.DBHealthCheckStatus, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, pgUnusedIndexesQuery, model.PGAdvisorMaxUnusedIndexes)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isPGPermissionDenied(err) {
			return []RawPGUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckPermissionDenied, "Permission denied reading pg_stat_user_indexes / pg_index."), nil
		}
		return []RawPGUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckUnavailable, "Unable to query PostgreSQL unused indexes."), nil
	}
	defer rows.Close()

	out := make([]RawPGUnusedIndex, 0, model.PGAdvisorMaxUnusedIndexes)
	for rows.Next() {
		var (
			schemaName, tableName, indexName string
			sizeBytes, idxSc                 int64
			isUnique, isPrimary, isPartition bool
		)
		if scanErr := rows.Scan(
			&schemaName, &tableName, &indexName,
			&sizeBytes, &idxSc, &isUnique, &isPrimary, &isPartition,
		); scanErr != nil {
			return nil, model.DBHealthCheckStatus{}, scanErr
		}
		out = append(out, RawPGUnusedIndex{
			SchemaName:     clampPGIdentLen(schemaName),
			TableName:      clampPGIdentLen(tableName),
			IndexName:      clampPGIdentLen(indexName),
			IndexSizeBytes: nonNegUint64(sizeBytes),
			IdxScan:        nonNegUint64(idxSc),
			IsUnique:       isUnique,
			IsPrimary:      isPrimary,
			IsPartition:    isPartition,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	return out, makeCheckStatus("unused_indexes", model.DBHealthCheckAvailable, ""), nil
}

func collectPGSeqScanHotspotsTx(ctx context.Context, tx pgx.Tx) ([]RawPGSeqScanHotspot, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, pgSeqScanHotspotsQuery, model.PGAdvisorMaxSeqScanHotspots)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, err
		}
		if isPGPermissionDenied(err) {
			return []RawPGSeqScanHotspot{}, nil
		}
		return nil, err
	}
	defer rows.Close()

	out := make([]RawPGSeqScanHotspot, 0, model.PGAdvisorMaxSeqScanHotspots)
	for rows.Next() {
		var (
			schemaName, tableName           string
			live, seqSc, idxSc, tableSizeBt int64
		)
		if scanErr := rows.Scan(
			&schemaName, &tableName,
			&live, &seqSc, &idxSc, &tableSizeBt,
		); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, RawPGSeqScanHotspot{
			SchemaName:     clampPGIdentLen(schemaName),
			TableName:      clampPGIdentLen(tableName),
			LiveTuples:     nonNegUint64(live),
			SeqScan:        nonNegUint64(seqSc),
			IdxScan:        nonNegUint64(idxSc),
			TableSizeBytes: nonNegUint64(tableSizeBt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func collectPGXIDHealthTx(ctx context.Context, tx pgx.Tx) (*RawPGXIDHealth, error) {
	out, _, err := collectPGXIDHealthWithCheckTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return &RawPGXIDHealth{
			XIDFreezeMaxAge:    200000000,
			MXIDFreezeMaxAge:   400000000,
			TopFreezeAgeTables: []model.DBDiagPGFreezeAgeTableItem{},
		}, nil
	}
	return out, nil
}

func collectPGXIDHealthWithCheckTx(ctx context.Context, tx pgx.Tx) (*RawPGXIDHealth, model.DBHealthCheckStatus, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	out := &RawPGXIDHealth{
		XIDFreezeMaxAge:    200000000,
		MXIDFreezeMaxAge:   400000000,
		TopFreezeAgeTables: []model.DBDiagPGFreezeAgeTableItem{},
	}

	var xidAge, xidFreezeMax, mxidAge, mxidFreezeMax int64
	if qErr := sub.QueryRow(ctx, `
		SELECT COALESCE(MAX(CASE WHEN datfrozenxid::text <> '0' THEN GREATEST(pg_catalog.age(datfrozenxid)::bigint, 0) ELSE 0 END), 0)::bigint,
		       pg_catalog.current_setting('autovacuum_freeze_max_age')::bigint,
		       COALESCE(MAX(CASE WHEN datminmxid::text <> '0' THEN GREATEST(pg_catalog.mxid_age(datminmxid)::bigint, 0) ELSE 0 END), 0)::bigint,
		       pg_catalog.current_setting('autovacuum_multixact_freeze_max_age')::bigint
		FROM pg_catalog.pg_database
		WHERE datallowconn
	`).Scan(&xidAge, &xidFreezeMax, &mxidAge, &mxidFreezeMax); qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return nil, model.DBHealthCheckStatus{}, qErr
		}
		if isPGPermissionDenied(qErr) {
			return nil, makeCheckStatus("pg_xid_wraparound", model.DBHealthCheckPermissionDenied, "Permission denied reading pg_database XID wraparound age."), nil
		}
		return nil, makeCheckStatus("pg_xid_wraparound", model.DBHealthCheckUnavailable, "Unable to query PostgreSQL XID wraparound age."), nil
	}
	out.XIDAge = nonNegUint64(xidAge)
	if xidFreezeMax > 0 {
		out.XIDFreezeMaxAge = uint64(xidFreezeMax)
	}
	out.MXIDAge = nonNegUint64(mxidAge)
	if mxidFreezeMax > 0 {
		out.MXIDFreezeMaxAge = uint64(mxidFreezeMax)
	}

	tbls, tErr := collectPGTopFreezeAgeTables(ctx, sub)
	if tErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(tErr) {
			return nil, model.DBHealthCheckStatus{}, tErr
		}
	} else if tbls != nil {
		out.TopFreezeAgeTables = tbls
	}

	if err := sub.Commit(ctx); err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	return out, makeCheckStatus("pg_xid_wraparound", model.DBHealthCheckAvailable, ""), nil
}

func collectPGIdleInTxTx(ctx context.Context, tx pgx.Tx, hasStatsRole bool) (*model.PGIdleInTxSummary, error) {
	if !hasStatsRole {
		return nil, nil
	}
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	summary, qErr := CollectPGIdleInTx(ctx, sub, hasStatsRole)
	if qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return nil, qErr
		}
		return nil, nil
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, err
	}
	return summary, nil
}

// EvaluatePGMaintenanceAdvisor deterministically classifies table bloat and
// autovacuum health, filters/quotes unused indexes and sequential-scan
// hotspots, enforces top-N caps, and aggregates summary counts.
func EvaluatePGMaintenanceAdvisor(
	databaseID uint64,
	databaseName string,
	res PGMaintenanceAdvisorResult,
) model.PGMaintenanceAdvisorResponse {
	tables := make([]model.PGTableMaintenanceItem, 0, len(res.Tables))
	for _, raw := range res.Tables {
		if isPGSystemSchemaName(raw.SchemaName) {
			continue
		}
		var (
			ratioPct     float64
			severity     string
			action       string
			suggestedSQL string
		)
		if res.TrackCountsDisabled {
			ratioPct = model.ComputePGDeadTupleRatioPct(raw.LiveTuples, raw.DeadTuples)
			severity = model.PGAdvisorSeverityHealthy
			action = model.PGAdvisorActionNone
			suggestedSQL = ""
		} else {
			ratioPct, severity, action, suggestedSQL = model.ClassifyPGTableMaintenance(
				raw.SchemaName,
				raw.TableName,
				raw.LiveTuples,
				raw.DeadTuples,
				raw.SeqScan,
				raw.IdxScan,
				raw.LastVacuumAt,
				raw.LastAutovacuumAt,
				raw.LastAnalyzeAt,
			)
		}
		repackEligible := false
		repackTarget := ""
		if !res.TrackCountsDisabled && model.IsPGRepackEligible(raw.HasPrimaryOrUniqueKey, raw.DeadTuples, ratioPct, raw.TableSizeBytes) {
			if target, ok := model.FormatPGRepackTarget(raw.SchemaName, raw.TableName); ok {
				repackEligible = true
				repackTarget = target
			}
		}
		tables = append(tables, model.PGTableMaintenanceItem{
			SchemaName:            raw.SchemaName,
			TableName:             raw.TableName,
			LiveTuples:            raw.LiveTuples,
			DeadTuples:            raw.DeadTuples,
			DeadTupleRatioPct:     ratioPct,
			TableSizeBytes:        raw.TableSizeBytes,
			SeqScan:               raw.SeqScan,
			IdxScan:               raw.IdxScan,
			LastVacuumAt:          cloneTimePtrUTC(raw.LastVacuumAt),
			LastAutovacuumAt:      cloneTimePtrUTC(raw.LastAutovacuumAt),
			LastAnalyzeAt:         cloneTimePtrUTC(raw.LastAnalyzeAt),
			Severity:              severity,
			RecommendedAction:     action,
			SuggestedSQL:          suggestedSQL,
			HasPrimaryOrUniqueKey: raw.HasPrimaryOrUniqueKey,
			RepackEligible:        repackEligible,
			RepackTarget:          repackTarget,
		})
	}
	sort.Slice(tables, func(i, j int) bool {
		if tables[i].DeadTupleRatioPct != tables[j].DeadTupleRatioPct {
			return tables[i].DeadTupleRatioPct > tables[j].DeadTupleRatioPct
		}
		if tables[i].DeadTuples != tables[j].DeadTuples {
			return tables[i].DeadTuples > tables[j].DeadTuples
		}
		if tables[i].TableSizeBytes != tables[j].TableSizeBytes {
			return tables[i].TableSizeBytes > tables[j].TableSizeBytes
		}
		if tables[i].SchemaName != tables[j].SchemaName {
			return tables[i].SchemaName < tables[j].SchemaName
		}
		return tables[i].TableName < tables[j].TableName
	})
	if len(tables) > model.PGAdvisorMaxTables {
		tables = tables[:model.PGAdvisorMaxTables]
	}

	unused := make([]model.PGUnusedIndexItem, 0, len(res.UnusedIndexes))
	if !res.TrackCountsDisabled {
		for _, raw := range res.UnusedIndexes {
			if isPGSystemSchemaName(raw.SchemaName) {
				continue
			}
			if raw.IdxScan != 0 || raw.IsPrimary || raw.IsUnique || raw.IsPartition {
				continue
			}
			unused = append(unused, model.PGUnusedIndexItem{
				SchemaName:     raw.SchemaName,
				TableName:      raw.TableName,
				IndexName:      raw.IndexName,
				IndexSizeBytes: raw.IndexSizeBytes,
				IdxScan:        raw.IdxScan,
				IsUnique:       raw.IsUnique,
				IsPrimary:      raw.IsPrimary,
				SuggestedSQL:   model.FormatPGDropIndexConcurrentlySQL(raw.SchemaName, raw.IndexName),
			})
		}
		sort.Slice(unused, func(i, j int) bool {
			if unused[i].IndexSizeBytes != unused[j].IndexSizeBytes {
				return unused[i].IndexSizeBytes > unused[j].IndexSizeBytes
			}
			if unused[i].SchemaName != unused[j].SchemaName {
				return unused[i].SchemaName < unused[j].SchemaName
			}
			if unused[i].TableName != unused[j].TableName {
				return unused[i].TableName < unused[j].TableName
			}
			return unused[i].IndexName < unused[j].IndexName
		})
		if len(unused) > model.PGAdvisorMaxUnusedIndexes {
			unused = unused[:model.PGAdvisorMaxUnusedIndexes]
		}
	}

	hotspots := make([]model.PGSeqScanHotspotItem, 0, len(res.SeqScanHotspots))
	if !res.TrackCountsDisabled {
		type tblKey struct {
			schema string
			table  string
		}
		seenHotspot := make(map[tblKey]struct{}, len(res.SeqScanHotspots))
		addHotspot := func(schemaName, tableName string, liveTuples, seqScan, idxScan, tableSizeBytes uint64) {
			if isPGSystemSchemaName(schemaName) {
				return
			}
			if !model.IsPGSeqScanHotspot(liveTuples, seqScan, idxScan) {
				return
			}
			k := tblKey{schema: schemaName, table: tableName}
			if _, dup := seenHotspot[k]; dup {
				return
			}
			seenHotspot[k] = struct{}{}
			hotspots = append(hotspots, model.PGSeqScanHotspotItem{
				SchemaName:     schemaName,
				TableName:      tableName,
				LiveTuples:     liveTuples,
				SeqScan:        seqScan,
				IdxScan:        idxScan,
				SeqScanPct:     model.ComputePGSeqScanPct(seqScan, idxScan),
				TableSizeBytes: tableSizeBytes,
				Guidance:       model.BuildPGSeqScanGuidance(idxScan),
			})
		}
		for _, raw := range res.SeqScanHotspots {
			addHotspot(raw.SchemaName, raw.TableName, raw.LiveTuples, raw.SeqScan, raw.IdxScan, raw.TableSizeBytes)
		}
		for _, raw := range res.Tables {
			addHotspot(raw.SchemaName, raw.TableName, raw.LiveTuples, raw.SeqScan, raw.IdxScan, raw.TableSizeBytes)
		}
		sort.Slice(hotspots, func(i, j int) bool {
			if hotspots[i].SeqScan != hotspots[j].SeqScan {
				return hotspots[i].SeqScan > hotspots[j].SeqScan
			}
			if hotspots[i].LiveTuples != hotspots[j].LiveTuples {
				return hotspots[i].LiveTuples > hotspots[j].LiveTuples
			}
			if hotspots[i].SchemaName != hotspots[j].SchemaName {
				return hotspots[i].SchemaName < hotspots[j].SchemaName
			}
			return hotspots[i].TableName < hotspots[j].TableName
		})
		if len(hotspots) > model.PGAdvisorMaxSeqScanHotspots {
			hotspots = hotspots[:model.PGAdvisorMaxSeqScanHotspots]
		}
	}

	summary := model.PGMaintenanceAdvisorSummary{
		TablesAnalyzed:      len(tables),
		UnusedIndexCount:    len(unused),
		SeqScanHotspotCount: len(hotspots),
	}
	for _, tbl := range tables {
		switch tbl.Severity {
		case model.PGAdvisorSeverityCritical:
			summary.BloatCriticalCount++
		case model.PGAdvisorSeverityWarning:
			if tbl.RecommendedAction == model.PGAdvisorActionVacuumAnalyze {
				summary.BloatWarningCount++
			}
		}
	}
	for _, idx := range unused {
		summary.UnusedIndexReclaimableBytes += idx.IndexSizeBytes
	}

	xidHealth := evaluatePGXIDHealth(res.XIDHealth)
	idleSummary := evaluatePGIdleInTxSummary(res.IdleInTx)

	return model.PGMaintenanceAdvisorResponse{
		DatabaseID:      databaseID,
		DatabaseName:    databaseName,
		CatalogDatabase: sanitizeBoundedText(res.CatalogDatabase, maxSanitizedFieldLength),
		Engine:          model.DBDiagEnginePostgreSQL,
		CollectedAt:     res.CollectedAt.UTC(),
		Summary:         summary,
		Tables:          tables,
		UnusedIndexes:   unused,
		SeqScanHotspots: hotspots,
		XIDHealth:       xidHealth,
		IdleInTxSummary: idleSummary,
	}
}

func evaluatePGXIDHealth(raw *RawPGXIDHealth) *model.PGXIDHealthSummary {
	out := &model.PGXIDHealthSummary{
		XIDFreezeMaxAge:    200000000,
		MXIDFreezeMaxAge:   400000000,
		Status:             model.DBDiagStatusHealthy,
		TopFreezeAgeTables: []model.DBDiagPGFreezeAgeTableItem{},
	}
	if raw == nil {
		return out
	}
	out.XIDAge = raw.XIDAge
	if raw.XIDFreezeMaxAge > 0 {
		out.XIDFreezeMaxAge = raw.XIDFreezeMaxAge
	}
	out.MXIDAge = raw.MXIDAge
	if raw.MXIDFreezeMaxAge > 0 {
		out.MXIDFreezeMaxAge = raw.MXIDFreezeMaxAge
	}
	out.XIDWraparoundPct = roundPct(float64(out.XIDAge) / pgMaxXIDWraparound * 100.0)
	xidFreezePct := roundPct(float64(out.XIDAge) / float64(out.XIDFreezeMaxAge) * 100.0)
	out.MXIDWraparoundPct = roundPct(float64(out.MXIDAge) / pgMaxXIDWraparound * 100.0)
	out.Status = EvaluatePGXIDHealthStatus(out.XIDWraparoundPct, xidFreezePct, out.MXIDWraparoundPct)

	tbls := make([]model.DBDiagPGFreezeAgeTableItem, 0, len(raw.TopFreezeAgeTables))
	for _, it := range raw.TopFreezeAgeTables {
		if isPGSystemSchemaName(it.SchemaName) {
			continue
		}
		sqlText := it.SuggestedSQL
		if sqlText == "" {
			sqlText = model.FormatPGVacuumFreezeAnalyzeSQL(it.SchemaName, it.TableName)
		}
		tbls = append(tbls, model.DBDiagPGFreezeAgeTableItem{
			SchemaName:     clampPGIdentLen(it.SchemaName),
			TableName:      clampPGIdentLen(it.TableName),
			XIDAge:         it.XIDAge,
			MXIDAge:        it.MXIDAge,
			TableSizeBytes: it.TableSizeBytes,
			SuggestedSQL:   sqlText,
		})
	}
	sort.Slice(tbls, func(i, j int) bool {
		iMax := max(tbls[i].XIDAge, tbls[i].MXIDAge)
		jMax := max(tbls[j].XIDAge, tbls[j].MXIDAge)
		if iMax != jMax {
			return iMax > jMax
		}
		if tbls[i].TableSizeBytes != tbls[j].TableSizeBytes {
			return tbls[i].TableSizeBytes > tbls[j].TableSizeBytes
		}
		if tbls[i].SchemaName != tbls[j].SchemaName {
			return tbls[i].SchemaName < tbls[j].SchemaName
		}
		return tbls[i].TableName < tbls[j].TableName
	})
	if len(tbls) > model.PGAdvisorMaxFreezeAgeTables {
		tbls = tbls[:model.PGAdvisorMaxFreezeAgeTables]
	}
	out.TopFreezeAgeTables = tbls
	return out
}

func evaluatePGIdleInTxSummary(raw *model.PGIdleInTxSummary) *model.PGIdleInTxSummary {
	if raw == nil {
		return nil
	}
	out := &model.PGIdleInTxSummary{
		Status:   model.DBDiagStatusHealthy,
		Sessions: []model.PGIdleInTxSessionItem{},
	}
	out.IdleInTxCount = raw.IdleInTxCount
	out.MaxIdleInTxSec = raw.MaxIdleInTxSec
	out.OldestXminAgeSec = raw.OldestXminAgeSec
	out.HasHoldingBackendXmin = raw.HasHoldingBackendXmin
	out.MaxIdleHoldingXminSec = raw.MaxIdleHoldingXminSec

	sessions := make([]model.PGIdleInTxSessionItem, 0, len(raw.Sessions))
	for _, s := range raw.Sessions {
		s.QueryPreview = RedactPGQueryPreview(s.QueryPreview)
		sessions = append(sessions, s)
	}
	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].IdleDurationSec != sessions[j].IdleDurationSec {
			return sessions[i].IdleDurationSec > sessions[j].IdleDurationSec
		}
		return sessions[i].PID < sessions[j].PID
	})
	if len(sessions) > model.PGAdvisorMaxIdleInTxSessions {
		sessions = sessions[:model.PGAdvisorMaxIdleInTxSessions]
	}
	out.Sessions = sessions
	out.Status = EvaluatePGIdleInTxStatus(out)
	return out
}

func isPGSystemSchemaName(schema string) bool {
	return schema == "pg_catalog" ||
		schema == "information_schema" ||
		strings.HasPrefix(schema, "pg_toast") ||
		strings.HasPrefix(schema, "pg_temp")
}

func nonNegUint64(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

func clampPGIdentLen(s string) string {
	return clampRunes(s, maxSanitizedFieldLength)
}

func cloneTimePtrUTC(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	cp := t.UTC()
	return &cp
}
