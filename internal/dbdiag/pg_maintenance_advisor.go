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
	SchemaName       string
	TableName        string
	LiveTuples       uint64
	DeadTuples       uint64
	TableSizeBytes   uint64
	SeqScan          uint64
	IdxScan          uint64
	LastVacuumAt     *time.Time
	LastAutovacuumAt *time.Time
	LastAnalyzeAt    *time.Time
}

// RawPGUnusedIndex holds raw read-only statistics from pg_stat_user_indexes
// joined with pg_index and pg_constraint.
type RawPGUnusedIndex struct {
	SchemaName     string
	TableName      string
	IndexName      string
	IndexSizeBytes uint64
	IdxScan        uint64
	IsUnique       bool
	IsPrimary      bool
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
	CollectedAt     time.Time
	Tables          []RawPGTableMaintenance
	UnusedIndexes   []RawPGUnusedIndex
	SeqScanHotspots []RawPGSeqScanHotspot
}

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
// pg_stat_user_indexes, pg_index, and pg_constraint. It NEVER reads user table
// rows or pg_stat_activity.query / pg_stat_statements.query text.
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

	if policy.IsProduction {
		privs, pErr := InspectPGPrivileges(ctx, conn)
		if pErr != nil || ctx.Err() != nil {
			return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
		}
		assessment := EvaluatePGPrivilegeAssessment(privs, model.DBDiagCredKindDiagnosticRO)
		if assessment.Overprivileged || assessment.Indeterminate {
			return PGMaintenanceAdvisorResult{}, ErrCredentialOverprivileged
		}
	}

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SET LOCAL default_transaction_read_only = on`); err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	tables, err := collectPGTableMaintenanceTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}
	unusedIndexes, err := collectPGUnusedIndexesTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}
	seqScanHotspots, err := collectPGSeqScanHotspotsTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return PGMaintenanceAdvisorResult{}, ErrTargetUnreachable
	}

	return PGMaintenanceAdvisorResult{
		CollectedAt:     now,
		Tables:          tables,
		UnusedIndexes:   unusedIndexes,
		SeqScanHotspots: seqScanHotspots,
	}, nil
}

func collectPGTableMaintenanceTx(ctx context.Context, tx pgx.Tx) ([]RawPGTableMaintenance, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, `
		SELECT COALESCE(s.schemaname, ''),
		       COALESCE(s.relname, ''),
		       GREATEST(COALESCE(s.n_live_tup, 0), 0)::bigint,
		       GREATEST(COALESCE(s.n_dead_tup, 0), 0)::bigint,
		       GREATEST(COALESCE(pg_catalog.pg_total_relation_size(s.relid), 0), 0)::bigint,
		       GREATEST(COALESCE(s.seq_scan, 0), 0)::bigint,
		       GREATEST(COALESCE(s.idx_scan, 0), 0)::bigint,
		       s.last_vacuum,
		       s.last_autovacuum,
		       GREATEST(s.last_analyze, s.last_autoanalyze)
		FROM pg_catalog.pg_stat_user_tables s
		WHERE COALESCE(s.schemaname, '') NOT IN ('pg_catalog', 'information_schema')
		  AND COALESCE(s.schemaname, '') NOT LIKE 'pg_toast%'
		  AND COALESCE(s.schemaname, '') NOT LIKE 'pg_temp%'
		ORDER BY
		    CASE
		        WHEN GREATEST(COALESCE(s.n_dead_tup, 0), 0) >= 100000
		             AND (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0)) > 0
		             AND (GREATEST(COALESCE(s.n_dead_tup, 0), 0)::double precision /
		                  (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0))::double precision) * 100.0 >= 10.0
		            THEN 3
		        WHEN GREATEST(COALESCE(s.n_dead_tup, 0), 0) >= 10000
		             AND (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0)) > 0
		             AND (GREATEST(COALESCE(s.n_dead_tup, 0), 0)::double precision /
		                  (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0))::double precision) * 100.0 >= 20.0
		            THEN 3
		        WHEN GREATEST(COALESCE(s.n_dead_tup, 0), 0) >= 1000
		             AND (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0)) > 0
		             AND (GREATEST(COALESCE(s.n_dead_tup, 0), 0)::double precision /
		                  (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0))::double precision) * 100.0 >= 10.0
		            THEN 2
		        WHEN GREATEST(COALESCE(s.n_dead_tup, 0), 0) >= 10000
		             AND (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0)) > 0
		             AND (GREATEST(COALESCE(s.n_dead_tup, 0), 0)::double precision /
		                  (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0))::double precision) * 100.0 >= 5.0
		            THEN 2
		        WHEN GREATEST(s.last_analyze, s.last_autoanalyze) IS NULL
		             AND s.last_vacuum IS NULL
		             AND s.last_autovacuum IS NULL
		             AND GREATEST(COALESCE(s.n_live_tup, 0), 0) >= 10000
		            THEN 2
		        WHEN GREATEST(COALESCE(s.seq_scan, 0), 0) > 100
		             AND GREATEST(COALESCE(s.n_live_tup, 0), 0) >= 10000
		             AND GREATEST(COALESCE(s.seq_scan, 0), 0)::numeric > GREATEST(COALESCE(s.idx_scan, 0), 0)::numeric * 3
		            THEN 1
		        ELSE 0
		    END DESC,
		    GREATEST(COALESCE(s.n_dead_tup, 0), 0) DESC,
		    CASE
		        WHEN (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0)) > 0
		            THEN GREATEST(COALESCE(s.n_dead_tup, 0), 0)::double precision /
		                 (GREATEST(COALESCE(s.n_live_tup, 0), 0) + GREATEST(COALESCE(s.n_dead_tup, 0), 0))::double precision
		        ELSE 0
		    END DESC,
		    COALESCE(s.schemaname, '') ASC,
		    COALESCE(s.relname, '') ASC
		LIMIT $1
	`, model.PGAdvisorMaxTables)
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
		)
		if scanErr := rows.Scan(
			&schemaName, &tableName,
			&live, &dead, &sizeBytes, &seqSc, &idxSc,
			&lastVac, &lastAutoVac, &lastAnalyzeVal,
		); scanErr != nil {
			return nil, scanErr
		}
		item := RawPGTableMaintenance{
			SchemaName:     clampPGIdentLen(schemaName),
			TableName:      clampPGIdentLen(tableName),
			LiveTuples:     nonNegUint64(live),
			DeadTuples:     nonNegUint64(dead),
			TableSizeBytes: nonNegUint64(sizeBytes),
			SeqScan:        nonNegUint64(seqSc),
			IdxScan:        nonNegUint64(idxSc),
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
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, `
		SELECT COALESCE(s.schemaname, ''),
		       COALESCE(s.relname, ''),
		       COALESCE(s.indexrelname, ''),
		       GREATEST(COALESCE(pg_catalog.pg_relation_size(s.indexrelid), 0), 0)::bigint,
		       GREATEST(COALESCE(s.idx_scan, 0), 0)::bigint,
		       COALESCE(i.indisunique, false),
		       COALESCE(i.indisprimary, false)
		FROM pg_catalog.pg_stat_user_indexes s
		JOIN pg_catalog.pg_index i ON i.indexrelid = s.indexrelid
		WHERE COALESCE(s.idx_scan, 0) = 0
		  AND NOT COALESCE(i.indisprimary, false)
		  AND NOT COALESCE(i.indisunique, false)
		  AND NOT EXISTS (
		      SELECT 1
		      FROM pg_catalog.pg_constraint c
		      WHERE c.conindid = i.indexrelid
		  )
		  AND COALESCE(s.schemaname, '') NOT IN ('pg_catalog', 'information_schema')
		  AND COALESCE(s.schemaname, '') NOT LIKE 'pg_toast%'
		  AND COALESCE(s.schemaname, '') NOT LIKE 'pg_temp%'
		ORDER BY GREATEST(COALESCE(pg_catalog.pg_relation_size(s.indexrelid), 0), 0) DESC,
		         COALESCE(s.schemaname, '') ASC,
		         COALESCE(s.relname, '') ASC,
		         COALESCE(s.indexrelname, '') ASC
		LIMIT $1
	`, model.PGAdvisorMaxUnusedIndexes)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, err
		}
		if isPGPermissionDenied(err) {
			return []RawPGUnusedIndex{}, nil
		}
		return nil, err
	}
	defer rows.Close()

	out := make([]RawPGUnusedIndex, 0, model.PGAdvisorMaxUnusedIndexes)
	for rows.Next() {
		var (
			schemaName, tableName, indexName string
			sizeBytes, idxSc                 int64
			isUnique, isPrimary              bool
		)
		if scanErr := rows.Scan(
			&schemaName, &tableName, &indexName,
			&sizeBytes, &idxSc, &isUnique, &isPrimary,
		); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, RawPGUnusedIndex{
			SchemaName:     clampPGIdentLen(schemaName),
			TableName:      clampPGIdentLen(tableName),
			IndexName:      clampPGIdentLen(indexName),
			IndexSizeBytes: nonNegUint64(sizeBytes),
			IdxScan:        nonNegUint64(idxSc),
			IsUnique:       isUnique,
			IsPrimary:      isPrimary,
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

func collectPGSeqScanHotspotsTx(ctx context.Context, tx pgx.Tx) ([]RawPGSeqScanHotspot, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, `
		SELECT COALESCE(s.schemaname, ''),
		       COALESCE(s.relname, ''),
		       GREATEST(COALESCE(s.n_live_tup, 0), 0)::bigint,
		       GREATEST(COALESCE(s.seq_scan, 0), 0)::bigint,
		       GREATEST(COALESCE(s.idx_scan, 0), 0)::bigint,
		       GREATEST(COALESCE(pg_catalog.pg_total_relation_size(s.relid), 0), 0)::bigint
		FROM pg_catalog.pg_stat_user_tables s
		WHERE GREATEST(COALESCE(s.seq_scan, 0), 0) > 100
		  AND GREATEST(COALESCE(s.n_live_tup, 0), 0) >= 10000
		  AND GREATEST(COALESCE(s.seq_scan, 0), 0)::numeric > GREATEST(COALESCE(s.idx_scan, 0), 0)::numeric * 3
		  AND COALESCE(s.schemaname, '') NOT IN ('pg_catalog', 'information_schema')
		  AND COALESCE(s.schemaname, '') NOT LIKE 'pg_toast%'
		  AND COALESCE(s.schemaname, '') NOT LIKE 'pg_temp%'
		ORDER BY GREATEST(COALESCE(s.seq_scan, 0), 0) DESC,
		         GREATEST(COALESCE(s.n_live_tup, 0), 0) DESC,
		         COALESCE(s.schemaname, '') ASC,
		         COALESCE(s.relname, '') ASC
		LIMIT $1
	`, model.PGAdvisorMaxSeqScanHotspots)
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
		ratioPct, severity, action, suggestedSQL := model.ClassifyPGTableMaintenance(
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
		tables = append(tables, model.PGTableMaintenanceItem{
			SchemaName:        raw.SchemaName,
			TableName:         raw.TableName,
			LiveTuples:        raw.LiveTuples,
			DeadTuples:        raw.DeadTuples,
			DeadTupleRatioPct: ratioPct,
			TableSizeBytes:    raw.TableSizeBytes,
			SeqScan:           raw.SeqScan,
			IdxScan:           raw.IdxScan,
			LastVacuumAt:      cloneTimePtrUTC(raw.LastVacuumAt),
			LastAutovacuumAt:  cloneTimePtrUTC(raw.LastAutovacuumAt),
			LastAnalyzeAt:     cloneTimePtrUTC(raw.LastAnalyzeAt),
			Severity:          severity,
			RecommendedAction: action,
			SuggestedSQL:      suggestedSQL,
		})
	}
	sort.Slice(tables, func(i, j int) bool {
		ri := pgTableSeverityRank(tables[i].Severity, tables[i].RecommendedAction)
		rj := pgTableSeverityRank(tables[j].Severity, tables[j].RecommendedAction)
		if ri != rj {
			return ri > rj
		}
		if tables[i].DeadTuples != tables[j].DeadTuples {
			return tables[i].DeadTuples > tables[j].DeadTuples
		}
		if tables[i].DeadTupleRatioPct != tables[j].DeadTupleRatioPct {
			return tables[i].DeadTupleRatioPct > tables[j].DeadTupleRatioPct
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
	for _, raw := range res.UnusedIndexes {
		if isPGSystemSchemaName(raw.SchemaName) {
			continue
		}
		if raw.IdxScan != 0 || raw.IsPrimary || raw.IsUnique {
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

	type tblKey struct {
		schema string
		table  string
	}
	seenHotspot := make(map[tblKey]struct{}, len(res.SeqScanHotspots))
	hotspots := make([]model.PGSeqScanHotspotItem, 0, len(res.SeqScanHotspots))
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

	return model.PGMaintenanceAdvisorResponse{
		DatabaseID:      databaseID,
		DatabaseName:    databaseName,
		Engine:          model.DBDiagEnginePostgreSQL,
		CollectedAt:     res.CollectedAt.UTC(),
		Summary:         summary,
		Tables:          tables,
		UnusedIndexes:   unused,
		SeqScanHotspots: hotspots,
	}
}

func pgTableSeverityRank(severity, action string) int {
	switch severity {
	case model.PGAdvisorSeverityCritical:
		return 3
	case model.PGAdvisorSeverityWarning:
		if action == model.PGAdvisorActionVacuumAnalyze {
			return 2
		}
		return 1
	default:
		return 0
	}
}

func isPGSystemSchemaName(schema string) bool {
	s := strings.ToLower(strings.TrimSpace(schema))
	return s == "pg_catalog" ||
		s == "information_schema" ||
		strings.HasPrefix(s, "pg_toast") ||
		strings.HasPrefix(s, "pg_temp")
}

func nonNegUint64(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

func clampPGIdentLen(s string) string {
	if len(s) > maxSanitizedFieldLength {
		return s[:maxSanitizedFieldLength]
	}
	return s
}

func cloneTimePtrUTC(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	cp := t.UTC()
	return &cp
}
