package dbdiag

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// tidbStaleStatsMinRows skips tiny seed/lookup tables whose row and modification
// counts are both below 1,000, while still flagging bulk-loaded un-analyzed
// tables (count=0, modify_count>=1000).
const tidbStaleStatsMinRows uint64 = 1000

// CollectHealthProfile collects safe read-only schema, index, storage,
// auto-increment saturation, TiDB stale stats, TiKV region skew, and bounded
// SHOW CREATE TABLE telemetry from a TiDB v7.5+/v8.5+ diagnostic target.
// Unsupported MySQL-only telemetry (DATA_FREE fragmentation and
// performance_schema.table_io_waits_summary_by_index_usage) is reported
// honestly as unsupported without crashing or fabricating healthy scores.
func (c *TiDBCollector) CollectHealthProfile(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (RawHealthProfileCollectResult, error) {
	now := c.now().UTC().Truncate(time.Microsecond)
	db, err := c.openDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return RawHealthProfileCollectResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	if info.Flavor != model.DBDiagFlavorTiDB {
		return RawHealthProfileCollectResult{}, ErrUnsupportedEngine
	}
	if _, err := enforceMySQLProductionLeastPrivilege(ctx, db, policy); err != nil {
		return RawHealthProfileCollectResult{}, err
	}
	return CollectTiDBHealthProfileFromDB(ctx, db, info, now)
}

// CollectTiDBHealthProfileFromDB executes bounded read-only catalog queries
// against an open TiDB handle.
func CollectTiDBHealthProfileFromDB(
	ctx context.Context,
	db *sql.DB,
	info ServerInfo,
	now time.Time,
) (RawHealthProfileCollectResult, error) {
	res := RawHealthProfileCollectResult{
		Server:                  info,
		CapturedAt:              now.UTC().Truncate(time.Microsecond),
		Checks:                  make([]model.DBHealthCheckStatus, 0, 8),
		MissingPrimaryKeyTables: []RawMissingPKTable{},
		TableSizes:              []RawTableSizeSample{},
		UnusedIndexes:           []RawUnusedIndex{},
		RedundantIndexes:        []RawRedundantIndex{},
		AutoIncRisks:            []RawAutoIncRisk{},
		TiDBStaleStats:          []RawTiDBStaleStats{},
		TiDBRegionSkews:         []RawTiDBRegionSkew{},
		SchemaCaptures:          []RawTableSchemaCapture{},
	}

	// 1. Tables without PRIMARY KEY.
	missingPK, pkCheck, err := queryMySQLMissingPrimaryKeys(ctx, db)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.MissingPrimaryKeyTables = missingPK
	res.Checks = append(res.Checks, pkCheck)

	// 2. Table sizes (TiDB reports DATA_LENGTH / INDEX_LENGTH; DATA_FREE fragmentation is N/A).
	sizes, sizeCheck, err := queryMySQLTableSizes(ctx, db, false)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.TableSizes = sizes
	res.Checks = append(res.Checks, sizeCheck)
	if sizeCheck.Status == model.DBHealthCheckAvailable || sizeCheck.Status == model.DBHealthCheckPartial {
		totalStorage, totErr := queryMySQLTotalUserStorage(ctx, db)
		if totErr != nil {
			return RawHealthProfileCollectResult{}, ErrTargetUnreachable
		}
		res.TotalUserStorage = totalStorage
	}
	res.Checks = append(res.Checks, makeCheckStatus(
		"table_bloat_fragmentation",
		model.DBHealthCheckUnsupported,
		"TiDB uses TiKV LSM-tree storage; MySQL DATA_FREE fragmentation metrics do not apply.",
	))

	// 3. Unused indexes (honestly unsupported on TiDB).
	res.Checks = append(res.Checks, makeCheckStatus(
		"unused_indexes",
		model.DBHealthCheckUnsupported,
		"TiDB does not expose MySQL performance_schema.table_io_waits_summary_by_index_usage.",
	))

	// 4. Redundant / prefix-covered indexes via information_schema.STATISTICS.
	redundant, redCheck, err := queryMySQLRedundantIndexes(ctx, db)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.RedundantIndexes = redundant
	res.Checks = append(res.Checks, redCheck)

	// 5. Auto-increment integer headroom saturation.
	autoInc, aiCheck, err := queryMySQLAutoIncSaturation(ctx, db)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.AutoIncRisks = autoInc
	res.Checks = append(res.Checks, aiCheck)

	// 6. TiDB stale optimizer statistics via mysql.stats_meta + information_schema.TABLES.
	staleStats, staleCheck, err := queryTiDBStaleStats(ctx, db)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.TiDBStaleStats = staleStats
	res.Checks = append(res.Checks, staleCheck)

	// 7. TiDB MVCC / TiKV region skew via INFORMATION_SCHEMA.TIKV_REGION_STATUS.
	regionSkews, regionCheck, err := queryTiDBRegionSkew(ctx, db)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.TiDBRegionSkews = regionSkews
	res.Checks = append(res.Checks, regionCheck)

	// 8. Bounded SHOW CREATE TABLE capture.
	captures, ddlCheck, err := captureMySQLTopTableDDLs(ctx, db, sizeCheck, sizes, healthMaxSchemaCaptures)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.SchemaCaptures = captures
	res.Checks = append(res.Checks, ddlCheck)

	return res, nil
}

// CollectSingleTableSnapshot captures bounded size + SHOW CREATE TABLE for a single TiDB table.
func (c *TiDBCollector) CollectSingleTableSnapshot(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	databaseName, tableName string,
) (SingleTableCaptureResult, error) {
	now := c.now().UTC().Truncate(time.Microsecond)
	db, err := c.openDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return SingleTableCaptureResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return SingleTableCaptureResult{}, ErrTargetUnreachable
	}
	if info.Flavor != model.DBDiagFlavorTiDB {
		return SingleTableCaptureResult{}, ErrUnsupportedEngine
	}
	if _, err := enforceMySQLProductionLeastPrivilege(ctx, db, policy); err != nil {
		return SingleTableCaptureResult{}, err
	}
	return collectMySQLOrTiDBSingleTable(ctx, db, now, databaseName, tableName, false)
}

func queryTiDBStaleStats(ctx context.Context, db *sql.DB) ([]RawTiDBStaleStats, model.DBHealthCheckStatus, error) {
	query := `
		SELECT t.TABLE_SCHEMA,
		       t.TABLE_NAME,
		       COALESCE(sm.count, 0),
		       COALESCE(sm.modify_count, 0)
		FROM information_schema.TABLES t
		JOIN mysql.stats_meta sm ON sm.table_id = t.TIDB_TABLE_ID
		WHERE t.TABLE_TYPE = 'BASE TABLE'
		  AND t.TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		  AND COALESCE(sm.modify_count, 0) > 0
		  AND GREATEST(COALESCE(sm.count, 0), COALESCE(sm.modify_count, 0)) >= ?
		ORDER BY (COALESCE(sm.modify_count, 0) / GREATEST(COALESCE(sm.count, 0), 1)) DESC,
		         COALESCE(sm.modify_count, 0) DESC
		LIMIT ?`
	rows, err := db.QueryContext(ctx, query, tidbStaleStatsMinRows, healthMaxTiDBStaleStats)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isMySQLAccessDenied(err) {
			return []RawTiDBStaleStats{}, makeCheckStatus("tidb_stale_stats", model.DBHealthCheckPermissionDenied, "Permission denied reading mysql.stats_meta."), nil
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			return []RawTiDBStaleStats{}, makeCheckStatus("tidb_stale_stats", model.DBHealthCheckUnsupported, "mysql.stats_meta or TIDB_TABLE_ID unavailable on this TiDB build."), nil
		}
		return []RawTiDBStaleStats{}, makeCheckStatus("tidb_stale_stats", model.DBHealthCheckUnavailable, "Unable to query TiDB stats_meta."), nil
	}
	defer rows.Close()

	out := make([]RawTiDBStaleStats, 0)
	for rows.Next() {
		var (
			schemaName, tblName string
			rowCount, modCount  int64
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &rowCount, &modCount); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBHealthCheckStatus{}, scanErr
			}
			return []RawTiDBStaleStats{}, makeCheckStatus("tidb_stale_stats", model.DBHealthCheckUnavailable, "Failed scanning TiDB stats_meta."), nil
		}
		rc := nonNegUint64(rowCount)
		mc := nonNegUint64(modCount)
		if rc < tidbStaleStatsMinRows && mc < tidbStaleStatsMinRows {
			continue
		}
		denom := float64(rc)
		if denom < 1 {
			denom = 1
		}
		stalePct := model.RoundTwoDecimals((float64(mc) / denom) * 100.0)
		if stalePct < 20.0 {
			continue
		}
		out = append(out, RawTiDBStaleStats{
			DatabaseName: clampIdent(schemaName),
			TableName:    clampIdent(tblName),
			RowCount:     rc,
			ModifyCount:  mc,
			StalePct:     stalePct,
		})
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return nil, model.DBHealthCheckStatus{}, rErr
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StalePct != out[j].StalePct {
			return out[i].StalePct > out[j].StalePct
		}
		if out[i].DatabaseName != out[j].DatabaseName {
			return out[i].DatabaseName < out[j].DatabaseName
		}
		return out[i].TableName < out[j].TableName
	})
	return out, makeCheckStatus("tidb_stale_stats", model.DBHealthCheckAvailable, ""), nil
}

func queryTiDBRegionSkew(ctx context.Context, db *sql.DB) ([]RawTiDBRegionSkew, model.DBHealthCheckStatus, error) {
	query := `
		SELECT COALESCE(DB_NAME, ''),
		       COALESCE(TABLE_NAME, ''),
		       COUNT(*),
		       SUM(CASE WHEN COALESCE(APPROXIMATE_SIZE, 0) <= 1 AND COALESCE(APPROXIMATE_KEYS, 0) = 0 THEN 1 ELSE 0 END),
		       SUM(COALESCE(APPROXIMATE_SIZE, 0))
		FROM INFORMATION_SCHEMA.TIKV_REGION_STATUS
		WHERE COALESCE(DB_NAME, '') <> ''
		  AND COALESCE(TABLE_NAME, '') <> ''
		  AND LOWER(COALESCE(DB_NAME, '')) NOT IN ` + mysqlSystemSchemasSQL + `
		GROUP BY DB_NAME, TABLE_NAME
		ORDER BY COUNT(*) DESC, DB_NAME ASC, TABLE_NAME ASC
		LIMIT ?`
	rows, err := db.QueryContext(ctx, query, healthMaxTiDBRegionSkews)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isMySQLAccessDenied(err) {
			return []RawTiDBRegionSkew{}, makeCheckStatus("tidb_mvcc_or_region_skew", model.DBHealthCheckPermissionDenied, "Permission denied reading INFORMATION_SCHEMA.TIKV_REGION_STATUS."), nil
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			return []RawTiDBRegionSkew{}, makeCheckStatus("tidb_mvcc_or_region_skew", model.DBHealthCheckUnsupported, "INFORMATION_SCHEMA.TIKV_REGION_STATUS unavailable (e.g. unistore or unsupported build)."), nil
		}
		return []RawTiDBRegionSkew{}, makeCheckStatus("tidb_mvcc_or_region_skew", model.DBHealthCheckUnavailable, "Unable to query TiKV region status."), nil
	}
	defer rows.Close()

	out := make([]RawTiDBRegionSkew, 0)
	for rows.Next() {
		var (
			dbName, tblName             string
			regionCnt, emptyCnt, sizeMB int64
		)
		if scanErr := rows.Scan(&dbName, &tblName, &regionCnt, &emptyCnt, &sizeMB); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBHealthCheckStatus{}, scanErr
			}
			return []RawTiDBRegionSkew{}, makeCheckStatus("tidb_mvcc_or_region_skew", model.DBHealthCheckUnavailable, "Failed scanning TiKV region status."), nil
		}
		rc := nonNegUint64(regionCnt)
		ec := nonNegUint64(emptyCnt)
		// Flag tables with large empty-region overhead (e.g. >= 50 empty regions or >= 50% empty with >= 20 regions).
		if ec >= 50 || (rc >= 20 && ec*2 >= rc) {
			out = append(out, RawTiDBRegionSkew{
				DatabaseName:     clampIdent(dbName),
				TableName:        clampIdent(tblName),
				RegionCount:      rc,
				EmptyRegionCount: ec,
				ApproxTotalBytes: nonNegUint64(sizeMB) * 1024 * 1024,
			})
		}
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return nil, model.DBHealthCheckStatus{}, rErr
		}
	}
	return out, makeCheckStatus("tidb_mvcc_or_region_skew", model.DBHealthCheckAvailable, ""), nil
}
