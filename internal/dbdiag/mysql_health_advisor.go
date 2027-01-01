package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

const mysqlSystemSchemasSQL = `('mysql','information_schema','performance_schema','sys','metrics_schema')`

// CollectHealthProfile collects safe read-only schema, index, storage/bloat,
// auto-increment saturation, and bounded SHOW CREATE TABLE telemetry from a
// MySQL, Percona, or MariaDB diagnostic target.
func (c *MySQLCollector) CollectHealthProfile(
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
	if info.Flavor == model.DBDiagFlavorTiDB {
		return RawHealthProfileCollectResult{}, ErrUnsupportedEngine
	}
	if _, err := enforceMySQLProductionLeastPrivilege(ctx, db, policy); err != nil {
		return RawHealthProfileCollectResult{}, err
	}
	return CollectMySQLHealthProfileFromDB(ctx, db, info, now)
}

// CollectMySQLHealthProfileFromDB executes bounded read-only catalog queries
// against an open MySQL/Percona/MariaDB handle.
func CollectMySQLHealthProfileFromDB(
	ctx context.Context,
	db *sql.DB,
	info ServerInfo,
	now time.Time,
) (RawHealthProfileCollectResult, error) {
	res := RawHealthProfileCollectResult{
		Server:                  info,
		CapturedAt:              now.UTC().Truncate(time.Microsecond),
		Checks:                  make([]model.DBHealthCheckStatus, 0, 6),
		MissingPrimaryKeyTables: []RawMissingPKTable{},
		TableSizes:              []RawTableSizeSample{},
		UnusedIndexes:           []RawUnusedIndex{},
		RedundantIndexes:        []RawRedundantIndex{},
		AutoIncRisks:            []RawAutoIncRisk{},
		SchemaCaptures:          []RawTableSchemaCapture{},
	}

	// 1. Tables without PRIMARY KEY.
	missingPK, pkCheck, err := queryMySQLMissingPrimaryKeys(ctx, db)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.MissingPrimaryKeyTables = missingPK
	res.Checks = append(res.Checks, pkCheck)

	// 2. Table sizes & InnoDB fragmentation/bloat (+ full-target storage total).
	sizes, sizeCheck, err := queryMySQLTableSizes(ctx, db, true)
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

	// 3. Unused non-PRIMARY, non-UNIQUE indexes via performance_schema.
	unused, unusedCheck, err := queryMySQLUnusedIndexes(ctx, db)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.UnusedIndexes = unused
	res.Checks = append(res.Checks, unusedCheck)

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

	// 6. Bounded SHOW CREATE TABLE capture for top largest user tables.
	captures, ddlCheck, err := captureMySQLTopTableDDLs(ctx, db, sizeCheck, sizes, healthMaxSchemaCaptures)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.SchemaCaptures = captures
	res.Checks = append(res.Checks, ddlCheck)

	return res, nil
}

// CollectSingleTableSnapshot captures bounded size + SHOW CREATE TABLE for a
// single MySQL/Percona/MariaDB table (used by GET /databases/{id}/tables/lifecycle?refresh=true).
func (c *MySQLCollector) CollectSingleTableSnapshot(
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
	if info.Flavor == model.DBDiagFlavorTiDB {
		return SingleTableCaptureResult{}, ErrUnsupportedEngine
	}
	if _, err := enforceMySQLProductionLeastPrivilege(ctx, db, policy); err != nil {
		return SingleTableCaptureResult{}, err
	}
	return collectMySQLOrTiDBSingleTable(ctx, db, now, databaseName, tableName, true)
}

func collectMySQLOrTiDBSingleTable(
	ctx context.Context,
	db *sql.DB,
	now time.Time,
	databaseName, tableName string,
	includeDataFree bool,
) (SingleTableCaptureResult, error) {
	dbName := strings.TrimSpace(databaseName)
	tblName := strings.TrimSpace(tableName)

	query := `
		SELECT TABLE_SCHEMA,
		       COALESCE(DATA_LENGTH, 0),
		       COALESCE(INDEX_LENGTH, 0),
		       COALESCE(DATA_FREE, 0),
		       COALESCE(TABLE_ROWS, 0)
		FROM information_schema.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE'
		  AND TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		  AND TABLE_NAME = ?`
	args := []any{tblName}
	limit := 2
	if dbName != "" {
		query += ` AND TABLE_SCHEMA = ?`
		args = append(args, dbName)
		limit = 1
	}
	query += ` ORDER BY TABLE_SCHEMA ASC LIMIT ?`
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		return SingleTableCaptureResult{}, err
	}
	defer rows.Close()

	type matchRow struct {
		db       string
		dataLen  int64
		idxLen   int64
		dataFree int64
		tblRows  int64
	}
	matches := make([]matchRow, 0, limit)
	for rows.Next() {
		var (
			rDB                                string
			dataLen, idxLen, dataFree, tblRows sql.NullInt64
		)
		if scanErr := rows.Scan(&rDB, &dataLen, &idxLen, &dataFree, &tblRows); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return SingleTableCaptureResult{}, ErrTargetUnreachable
			}
			return SingleTableCaptureResult{}, scanErr
		}
		matches = append(matches, matchRow{
			db:       clampIdent(rDB),
			dataLen:  dataLen.Int64,
			idxLen:   idxLen.Int64,
			dataFree: dataFree.Int64,
			tblRows:  tblRows.Int64,
		})
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		return SingleTableCaptureResult{}, rErr
	}
	if len(matches) == 0 {
		return SingleTableCaptureResult{
			CapturedAt:   now,
			DatabaseName: dbName,
			TableName:    tblName,
		}, nil
	}
	if dbName == "" && len(matches) > 1 {
		return SingleTableCaptureResult{}, fmt.Errorf("%w: table %q matches multiple databases (%s, %s)", ErrAmbiguousTableDatabase, tblName, matches[0].db, matches[1].db)
	}

	m := matches[0]
	sample := buildMySQLTableSizeSample(m.db, tblName, m.dataLen, m.idxLen, m.dataFree, m.tblRows, includeDataFree)
	rawDDL, ddlErr := showCreateMySQLTable(ctx, db, m.db, tblName)
	var ddlReason string
	if ddlErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(ddlErr) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		if isMySQLAccessDenied(ddlErr) {
			ddlReason = "Permission denied executing SHOW CREATE TABLE during single-table refresh."
		} else {
			ddlReason = "Unable to capture SHOW CREATE TABLE DDL during single-table refresh."
		}
	}

	return SingleTableCaptureResult{
		CapturedAt:           now,
		DatabaseName:         m.db,
		TableName:            tblName,
		SizeSample:           &sample,
		RawDDL:               rawDDL,
		DDLUnavailableReason: ddlReason,
	}, nil
}

func queryMySQLMissingPrimaryKeys(ctx context.Context, db *sql.DB) ([]RawMissingPKTable, model.DBHealthCheckStatus, error) {
	query := `
		SELECT t.TABLE_SCHEMA,
		       t.TABLE_NAME,
		       COALESCE(t.TABLE_ROWS, 0),
		       COALESCE(t.DATA_LENGTH, 0) + COALESCE(t.INDEX_LENGTH, 0)
		FROM information_schema.TABLES t
		LEFT JOIN information_schema.TABLE_CONSTRAINTS tc
		  ON tc.TABLE_SCHEMA = t.TABLE_SCHEMA
		 AND tc.TABLE_NAME = t.TABLE_NAME
		 AND tc.CONSTRAINT_TYPE = 'PRIMARY KEY'
		WHERE t.TABLE_TYPE = 'BASE TABLE'
		  AND t.TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		  AND tc.CONSTRAINT_NAME IS NULL
		ORDER BY (COALESCE(t.DATA_LENGTH, 0) + COALESCE(t.INDEX_LENGTH, 0)) DESC,
		         t.TABLE_SCHEMA ASC, t.TABLE_NAME ASC
		LIMIT ?`
	rows, err := db.QueryContext(ctx, query, healthMaxMissingPKTables)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isMySQLAccessDenied(err) {
			return []RawMissingPKTable{}, makeCheckStatus("missing_primary_key", model.DBHealthCheckPermissionDenied, "Permission denied reading information_schema.TABLE_CONSTRAINTS."), nil
		}
		return []RawMissingPKTable{}, makeCheckStatus("missing_primary_key", model.DBHealthCheckUnavailable, "Unable to query tables without PRIMARY KEY."), nil
	}
	defer rows.Close()

	out := make([]RawMissingPKTable, 0)
	for rows.Next() {
		var (
			schemaName, tblName string
			estRows, totalBytes int64
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &estRows, &totalBytes); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBHealthCheckStatus{}, scanErr
			}
			return []RawMissingPKTable{}, makeCheckStatus("missing_primary_key", model.DBHealthCheckUnavailable, "Failed scanning tables without PRIMARY KEY."), nil
		}
		out = append(out, RawMissingPKTable{
			DatabaseName:  clampIdent(schemaName),
			TableName:     clampIdent(tblName),
			EstimatedRows: nonNegUint64(estRows),
			TotalBytes:    nonNegUint64(totalBytes),
		})
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return nil, model.DBHealthCheckStatus{}, rErr
		}
	}
	return out, makeCheckStatus("missing_primary_key", model.DBHealthCheckAvailable, ""), nil
}

func queryMySQLTableSizes(ctx context.Context, db *sql.DB, includeDataFree bool) ([]RawTableSizeSample, model.DBHealthCheckStatus, error) {
	query := `
		SELECT TABLE_SCHEMA,
		       TABLE_NAME,
		       COALESCE(DATA_LENGTH, 0),
		       COALESCE(INDEX_LENGTH, 0),
		       COALESCE(DATA_FREE, 0),
		       COALESCE(TABLE_ROWS, 0)
		FROM information_schema.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE'
		  AND TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		ORDER BY (COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0)) DESC,
		         TABLE_SCHEMA ASC, TABLE_NAME ASC
		LIMIT ?`
	rows, err := db.QueryContext(ctx, query, healthMaxTableSizes)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isMySQLAccessDenied(err) {
			return []RawTableSizeSample{}, makeCheckStatus("table_sizes_and_bloat", model.DBHealthCheckPermissionDenied, "Permission denied reading information_schema.TABLES."), nil
		}
		return []RawTableSizeSample{}, makeCheckStatus("table_sizes_and_bloat", model.DBHealthCheckUnavailable, "Unable to query information_schema.TABLES."), nil
	}
	defer rows.Close()

	out := make([]RawTableSizeSample, 0)
	for rows.Next() {
		var (
			schemaName, tblName              string
			dataLen, idxLen, dataFree, nRows int64
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &dataLen, &idxLen, &dataFree, &nRows); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBHealthCheckStatus{}, scanErr
			}
			return []RawTableSizeSample{}, makeCheckStatus("table_sizes_and_bloat", model.DBHealthCheckUnavailable, "Failed scanning information_schema.TABLES."), nil
		}
		out = append(out, buildMySQLTableSizeSample(schemaName, tblName, dataLen, idxLen, dataFree, nRows, includeDataFree))
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return nil, model.DBHealthCheckStatus{}, rErr
		}
	}
	checkKey := "table_sizes_and_bloat"
	if !includeDataFree {
		checkKey = "table_sizes"
	}
	return out, makeCheckStatus(checkKey, model.DBHealthCheckAvailable, ""), nil
}

// queryMySQLTotalUserStorage sums DATA_LENGTH and INDEX_LENGTH across ALL
// non-system user base tables so targets with >200 tables are never under-counted
// in capacity forecasting.
func queryMySQLTotalUserStorage(ctx context.Context, db *sql.DB) (*RawTargetStorageTotal, error) {
	query := `
		SELECT CAST(COALESCE(SUM(COALESCE(DATA_LENGTH, 0)), 0) AS UNSIGNED),
		       CAST(COALESCE(SUM(COALESCE(INDEX_LENGTH, 0)), 0) AS UNSIGNED)
		FROM information_schema.TABLES
		WHERE TABLE_TYPE = 'BASE TABLE'
		  AND TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL
	var dataBytes, indexBytes uint64
	if err := db.QueryRowContext(ctx, query).Scan(&dataBytes, &indexBytes); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, err
		}
		return nil, nil
	}
	return &RawTargetStorageTotal{
		DataBytes:  dataBytes,
		IndexBytes: indexBytes,
		TotalBytes: dataBytes + indexBytes,
	}, nil
}

// ComputeMySQLBloatRatioPct computes DATA_FREE / (DATA_LENGTH + INDEX_LENGTH) * 100
// clamped cleanly to [0, 100] and rounded to 2 decimal places when denominator > 0.
func ComputeMySQLBloatRatioPct(dataBytes, indexBytes, dataFreeBytes uint64) *float64 {
	denom := dataBytes + indexBytes
	if denom == 0 {
		return nil
	}
	pct := (float64(dataFreeBytes) / float64(denom)) * 100.0
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	rounded := model.RoundTwoDecimals(pct)
	return &rounded
}

func buildMySQLTableSizeSample(schemaName, tblName string, dataLen, idxLen, dataFree, nRows int64, includeDataFree bool) RawTableSizeSample {
	d := nonNegUint64(dataLen)
	ix := nonNegUint64(idxLen)
	sample := RawTableSizeSample{
		DatabaseName:  clampIdent(schemaName),
		TableName:     clampIdent(tblName),
		DataBytes:     d,
		IndexBytes:    ix,
		EstimatedRows: nonNegUint64(nRows),
	}
	if includeDataFree {
		f := nonNegUint64(dataFree)
		sample.FreeOrDeadBytes = &f
		sample.BloatRatioPct = ComputeMySQLBloatRatioPct(d, ix, f)
	}
	return sample
}

func queryMySQLUnusedIndexes(ctx context.Context, db *sql.DB) ([]RawUnusedIndex, model.DBHealthCheckStatus, error) {
	psOn, psErr := isPerformanceSchemaEnabled(ctx, db)
	if psErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(psErr) {
			return nil, model.DBHealthCheckStatus{}, psErr
		}
		if isMySQLAccessDenied(psErr) {
			return []RawUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckPermissionDenied, "Permission denied checking performance_schema."), nil
		}
		return []RawUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckUnavailable, "Unable to inspect performance_schema status."), nil
	}
	if !psOn {
		return []RawUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckUnavailable, "performance_schema is disabled on this MySQL instance."), nil
	}

	// Strictly exclude PRIMARY and UNIQUE indexes (NON_UNIQUE = 0).
	query := `
		SELECT u.OBJECT_SCHEMA,
		       u.OBJECT_NAME,
		       u.INDEX_NAME
		FROM performance_schema.table_io_waits_summary_by_index_usage u
		JOIN (
			SELECT DISTINCT TABLE_SCHEMA, TABLE_NAME, INDEX_NAME
			FROM information_schema.STATISTICS
			WHERE NON_UNIQUE = 1
			  AND INDEX_NAME <> 'PRIMARY'
			  AND TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		) s
		  ON s.TABLE_SCHEMA = u.OBJECT_SCHEMA
		 AND s.TABLE_NAME = u.OBJECT_NAME
		 AND s.INDEX_NAME = u.INDEX_NAME
		WHERE u.OBJECT_TYPE = 'TABLE'
		  AND u.INDEX_NAME IS NOT NULL
		  AND u.INDEX_NAME <> 'PRIMARY'
		  AND u.COUNT_STAR = 0
		  AND u.OBJECT_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		ORDER BY u.OBJECT_SCHEMA ASC, u.OBJECT_NAME ASC, u.INDEX_NAME ASC
		LIMIT ?`
	rows, err := db.QueryContext(ctx, query, healthMaxUnusedIndexes)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isMySQLAccessDenied(err) {
			return []RawUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckPermissionDenied, "Permission denied reading performance_schema.table_io_waits_summary_by_index_usage."), nil
		}
		return []RawUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckUnavailable, "Unused index telemetry unavailable on this server."), nil
	}
	defer rows.Close()

	out := make([]RawUnusedIndex, 0)
	for rows.Next() {
		var schemaName, tblName, idxName string
		if scanErr := rows.Scan(&schemaName, &tblName, &idxName); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBHealthCheckStatus{}, scanErr
			}
			return []RawUnusedIndex{}, makeCheckStatus("unused_indexes", model.DBHealthCheckUnavailable, "Failed scanning unused indexes."), nil
		}
		out = append(out, RawUnusedIndex{
			DatabaseName: clampIdent(schemaName),
			TableName:    clampIdent(tblName),
			IndexName:    clampIdent(idxName),
		})
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return nil, model.DBHealthCheckStatus{}, rErr
		}
	}
	if len(out) == 0 {
		return out, makeCheckStatus("unused_indexes", model.DBHealthCheckAvailable, ""), nil
	}

	// Enrich unused secondary index candidates with real InnoDB page sizes from
	// mysql.innodb_index_stats (stat_name = 'size' * @@innodb_page_size) so
	// unusedIndexMinMib filters accurately.
	knownCount, statsReadable, statsErr := enrichMySQLUnusedIndexSizes(ctx, db, out)
	if statsErr != nil {
		return nil, model.DBHealthCheckStatus{}, statsErr
	}
	if !statsReadable {
		return out, makeCheckStatus(
			"unused_indexes",
			model.DBHealthCheckPartial,
			"Unused secondary indexes were detected via performance_schema, but mysql.innodb_index_stats was unreadable; unusedIndexMinMib threshold could not be evaluated.",
		), nil
	}
	if knownCount < len(out) {
		return out, makeCheckStatus(
			"unused_indexes",
			model.DBHealthCheckPartial,
			"One or more unused secondary indexes lacked mysql.innodb_index_stats size telemetry; unusedIndexMinMib threshold applied only where size was known.",
		), nil
	}
	return out, makeCheckStatus("unused_indexes", model.DBHealthCheckAvailable, ""), nil
}

func enrichMySQLUnusedIndexSizes(ctx context.Context, db *sql.DB, items []RawUnusedIndex) (knownCount int, readable bool, transportErr error) {
	if len(items) == 0 {
		return 0, true, nil
	}
	placeholders := make([]string, len(items))
	args := make([]any, 0, len(items)*3)
	for i, it := range items {
		placeholders[i] = "(?, ?, ?)"
		args = append(args, it.DatabaseName, it.TableName, it.IndexName)
	}
	query := `
		SELECT database_name,
		       table_name,
		       index_name,
		       CAST(COALESCE(stat_value, 0) AS UNSIGNED) * CAST(COALESCE(@@innodb_page_size, 16384) AS UNSIGNED)
		FROM mysql.innodb_index_stats
		WHERE stat_name = 'size'
		  AND (database_name, table_name, index_name) IN (` + strings.Join(placeholders, ", ") + `)`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return 0, false, err
		}
		return 0, false, nil
	}
	defer rows.Close()

	sizeByKey := make(map[string]uint64, len(items))
	keyFn := func(dbN, tblN, idxN string) string {
		return strings.ToLower(dbN) + "\x00" + strings.ToLower(tblN) + "\x00" + strings.ToLower(idxN)
	}
	for rows.Next() {
		var (
			dbN, tblN, idxN string
			sizeBytes       uint64
		)
		if scanErr := rows.Scan(&dbN, &tblN, &idxN, &sizeBytes); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return 0, false, scanErr
			}
			return 0, false, nil
		}
		sizeByKey[keyFn(dbN, tblN, idxN)] = sizeBytes
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return 0, false, rErr
		}
		return 0, false, nil
	}
	for i := range items {
		if sz, ok := sizeByKey[keyFn(items[i].DatabaseName, items[i].TableName, items[i].IndexName)]; ok {
			v := sz
			items[i].IndexSizeBytes = &v
			knownCount++
		}
	}
	return knownCount, true, nil
}

func queryMySQLRedundantIndexes(ctx context.Context, db *sql.DB) ([]RawRedundantIndex, model.DBHealthCheckStatus, error) {
	query := `
		SELECT TABLE_SCHEMA,
		       TABLE_NAME,
		       INDEX_NAME,
		       NON_UNIQUE,
		       SEQ_IN_INDEX,
		       COALESCE(COLUMN_NAME, ''),
		       SUB_PART,
		       COALESCE(INDEX_TYPE, 'BTREE')
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		ORDER BY TABLE_SCHEMA ASC, TABLE_NAME ASC, INDEX_NAME ASC, SEQ_IN_INDEX ASC
		LIMIT ?`
	rows, err := db.QueryContext(ctx, query, healthMaxStatisticsRows+1)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isMySQLAccessDenied(err) {
			return []RawRedundantIndex{}, makeCheckStatus("redundant_indexes", model.DBHealthCheckPermissionDenied, "Permission denied reading information_schema.STATISTICS."), nil
		}
		return []RawRedundantIndex{}, makeCheckStatus("redundant_indexes", model.DBHealthCheckUnavailable, "Unable to query information_schema.STATISTICS."), nil
	}
	defer rows.Close()

	cols := make([]RawIndexColumn, 0, 128)
	for rows.Next() {
		var (
			schemaName, tblName, idxName, colName, idxType string
			nonUnique, seqInIdx                            int
			subPart                                        sql.NullInt64
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &idxName, &nonUnique, &seqInIdx, &colName, &subPart, &idxType); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBHealthCheckStatus{}, scanErr
			}
			return []RawRedundantIndex{}, makeCheckStatus("redundant_indexes", model.DBHealthCheckUnavailable, "Failed scanning information_schema.STATISTICS."), nil
		}
		var sp *int
		if subPart.Valid && subPart.Int64 > 0 {
			v := int(subPart.Int64)
			sp = &v
		}
		clampedIdx := clampIdent(idxName)
		cols = append(cols, RawIndexColumn{
			DatabaseName: clampIdent(schemaName),
			TableName:    clampIdent(tblName),
			IndexName:    clampedIdx,
			IsPrimary:    strings.EqualFold(clampedIdx, "PRIMARY"),
			NonUnique:    nonUnique != 0,
			SeqInIndex:   seqInIdx,
			ColumnName:   clampIdent(colName),
			SubPart:      sp,
			IndexType:    strings.ToUpper(strings.TrimSpace(idxType)),
		})
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return nil, model.DBHealthCheckStatus{}, rErr
		}
	}
	trimmedCols, truncated := trimTruncatedTrailingIndexGroup(cols, healthMaxStatisticsRows)
	check := makeCheckStatus("redundant_indexes", model.DBHealthCheckAvailable, "")
	if truncated {
		check = makeCheckStatus(
			"redundant_indexes",
			model.DBHealthCheckPartial,
			"Index catalog scan reached the 3,000 key-part limit; trailing incomplete index definitions were excluded.",
		)
	}
	return FindRedundantIndexesForEngine(model.DBDiagEngineMySQL, trimmedCols), check, nil
}

// trimTruncatedTrailingIndexGroup drops any potentially incomplete trailing
// (DatabaseName, TableName, IndexName) group when an ordered catalog query
// returns more than maxRows rows (fetched with LIMIT maxRows+1).
func trimTruncatedTrailingIndexGroup(rows []RawIndexColumn, maxRows int) ([]RawIndexColumn, bool) {
	if maxRows <= 0 || len(rows) <= maxRows {
		return rows, false
	}
	bounded := rows[:maxRows]
	last := bounded[len(bounded)-1]
	cut := len(bounded)
	for cut > 0 {
		cur := bounded[cut-1]
		if cur.DatabaseName == last.DatabaseName && cur.TableName == last.TableName && cur.IndexName == last.IndexName {
			cut--
			continue
		}
		break
	}
	return bounded[:cut], true
}

// FindRedundantIndexes detects strictly redundant / leftmost-prefix-covered
// indexes using MySQL/TiDB case-insensitive column-name semantics.
func FindRedundantIndexes(rows []RawIndexColumn) []RawRedundantIndex {
	return FindRedundantIndexesForEngine(model.DBDiagEngineMySQL, rows)
}

// FindRedundantIndexesForEngine detects strictly redundant / leftmost-prefix-covered
// indexes using engine-specific identifier semantics (case-sensitive column names
// for PostgreSQL; case-insensitive for MySQL/TiDB) while NEVER suggesting dropping
// a PRIMARY KEY or a UNIQUE constraint that is not fully enforced by another
// PRIMARY/UNIQUE index on the exact same key columns.
func FindRedundantIndexesForEngine(engine string, rows []RawIndexColumn) []RawRedundantIndex {
	caseSensitiveCols := strings.EqualFold(strings.TrimSpace(engine), model.DBDiagEnginePostgreSQL)
	colsEqual := func(a, b string) bool {
		if caseSensitiveCols {
			return a == b
		}
		return strings.EqualFold(a, b)
	}

	type idxCol struct {
		seq     int
		name    string
		subPart *int
	}
	type idxDef struct {
		dbName    string
		tblName   string
		indexName string
		isPrimary bool
		nonUnique bool
		indexType string
		cols      []idxCol
		hasExpr   bool
	}
	type tblKey struct {
		db  string
		tbl string
	}
	type idxKey struct {
		db  string
		tbl string
		idx string
	}

	idxMap := make(map[idxKey]*idxDef)
	for _, r := range rows {
		if r.TableName == "" || r.IndexName == "" {
			continue
		}
		k := idxKey{db: r.DatabaseName, tbl: r.TableName, idx: r.IndexName}
		def, ok := idxMap[k]
		if !ok {
			idxType := strings.ToUpper(strings.TrimSpace(r.IndexType))
			if idxType == "" {
				idxType = "BTREE"
			}
			isPrim := r.IsPrimary
			if !caseSensitiveCols && strings.EqualFold(r.IndexName, "PRIMARY") {
				isPrim = true
			}
			def = &idxDef{
				dbName:    r.DatabaseName,
				tblName:   r.TableName,
				indexName: r.IndexName,
				isPrimary: isPrim,
				nonUnique: r.NonUnique && !isPrim,
				indexType: idxType,
			}
			idxMap[k] = def
		}
		if strings.TrimSpace(r.ColumnName) == "" {
			def.hasExpr = true
			continue
		}
		def.cols = append(def.cols, idxCol{
			seq:     r.SeqInIndex,
			name:    r.ColumnName,
			subPart: r.SubPart,
		})
	}

	byTable := make(map[tblKey][]*idxDef)
	for _, def := range idxMap {
		if def.hasExpr || len(def.cols) == 0 {
			continue
		}
		if def.indexType == "FULLTEXT" || def.indexType == "SPATIAL" || def.indexType == "GIN" || def.indexType == "GIST" {
			continue
		}
		sort.Slice(def.cols, func(i, j int) bool {
			return def.cols[i].seq < def.cols[j].seq
		})
		tk := tblKey{db: def.dbName, tbl: def.tblName}
		byTable[tk] = append(byTable[tk], def)
	}

	subPartCovered := func(candSP, coverSP *int) bool {
		if coverSP == nil {
			return true
		}
		if candSP == nil {
			return false
		}
		return *coverSP >= *candSP
	}

	prefixCovers := func(cand, cover *idxDef) bool {
		if cand.indexType != cover.indexType {
			return false
		}
		if len(cover.cols) < len(cand.cols) {
			return false
		}
		for i := range cand.cols {
			if !colsEqual(cand.cols[i].name, cover.cols[i].name) {
				return false
			}
			if !subPartCovered(cand.cols[i].subPart, cover.cols[i].subPart) {
				return false
			}
		}
		return true
	}

	sameSubParts := func(a, b *idxDef) bool {
		if len(a.cols) != len(b.cols) {
			return false
		}
		for i := range a.cols {
			if (a.cols[i].subPart == nil) != (b.cols[i].subPart == nil) {
				return false
			}
			if a.cols[i].subPart != nil && *a.cols[i].subPart != *b.cols[i].subPart {
				return false
			}
		}
		return true
	}

	colNames := func(def *idxDef) []string {
		names := make([]string, len(def.cols))
		for i, c := range def.cols {
			names[i] = c.name
		}
		return names
	}

	out := make([]RawRedundantIndex, 0)
	for _, defs := range byTable {
		sort.Slice(defs, func(i, j int) bool {
			if defs[i].isPrimary != defs[j].isPrimary {
				return defs[i].isPrimary
			}
			if defs[i].nonUnique != defs[j].nonUnique {
				return !defs[i].nonUnique
			}
			if len(defs[i].cols) != len(defs[j].cols) {
				return len(defs[i].cols) > len(defs[j].cols)
			}
			return defs[i].indexName < defs[j].indexName
		})

		for _, cand := range defs {
			// Never flag PRIMARY KEY as redundant.
			if cand.isPrimary {
				continue
			}
			var coveredBy *idxDef
			for _, cover := range defs {
				if cover.indexName == cand.indexName {
					continue
				}
				if !prefixCovers(cand, cover) {
					continue
				}
				// Protect UNIQUE constraints: a UNIQUE index can ONLY be redundant
				// if covered by PRIMARY or another UNIQUE index on the EXACT SAME columns.
				if !cand.nonUnique {
					if cover.nonUnique {
						continue
					}
					if len(cover.cols) != len(cand.cols) {
						continue
					}
					if !sameSubParts(cand, cover) {
						continue
					}
					if !cover.isPrimary && cand.indexName < cover.indexName {
						continue
					}
					coveredBy = cover
					break
				}
				// Non-unique candidate index: if exact column+subpart duplicate with another
				// non-unique index, deterministically keep the lexicographically smaller name.
				if cover.nonUnique && len(cover.cols) == len(cand.cols) && sameSubParts(cand, cover) {
					if cand.indexName < cover.indexName {
						continue
					}
				}
				coveredBy = cover
				break
			}
			if coveredBy != nil {
				out = append(out, RawRedundantIndex{
					DatabaseName:     cand.dbName,
					TableName:        cand.tblName,
					IndexName:        cand.indexName,
					CoveredByIndex:   coveredBy.indexName,
					IndexColumns:     colNames(cand),
					CoveredByColumns: colNames(coveredBy),
					IsUnique:         !cand.nonUnique,
				})
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].DatabaseName != out[j].DatabaseName {
			return out[i].DatabaseName < out[j].DatabaseName
		}
		if out[i].TableName != out[j].TableName {
			return out[i].TableName < out[j].TableName
		}
		return out[i].IndexName < out[j].IndexName
	})
	return out
}

// ComputeAutoIncSaturation computes the integer ceiling and utilization
// percentage for MySQL/TiDB integer AUTO_INCREMENT columns.
func ComputeAutoIncSaturation(dataType, columnType string, current uint64) (uint64, float64, bool) {
	dt := strings.ToLower(strings.TrimSpace(dataType))
	unsigned := strings.Contains(strings.ToLower(columnType), "unsigned")

	var maxVal uint64
	switch dt {
	case "tinyint":
		if unsigned {
			maxVal = math.MaxUint8
		} else {
			maxVal = math.MaxInt8
		}
	case "smallint":
		if unsigned {
			maxVal = math.MaxUint16
		} else {
			maxVal = math.MaxInt16
		}
	case "mediumint":
		if unsigned {
			maxVal = 16777215
		} else {
			maxVal = 8388607
		}
	case "int", "integer":
		if unsigned {
			maxVal = math.MaxUint32
		} else {
			maxVal = math.MaxInt32
		}
	case "bigint":
		if unsigned {
			maxVal = math.MaxUint64
		} else {
			maxVal = math.MaxInt64
		}
	default:
		return 0, 0, false
	}

	pct := (float64(current) / float64(maxVal)) * 100.0
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return maxVal, model.RoundTwoDecimals(pct), true
}

func queryMySQLAutoIncSaturation(ctx context.Context, db *sql.DB) ([]RawAutoIncRisk, model.DBHealthCheckStatus, error) {
	query := `
		SELECT t.TABLE_SCHEMA,
		       t.TABLE_NAME,
		       c.COLUMN_NAME,
		       c.DATA_TYPE,
		       c.COLUMN_TYPE,
		       t.AUTO_INCREMENT
		FROM information_schema.TABLES t
		JOIN information_schema.COLUMNS c
		  ON c.TABLE_SCHEMA = t.TABLE_SCHEMA
		 AND c.TABLE_NAME = t.TABLE_NAME
		 AND LOWER(c.EXTRA) LIKE '%auto_increment%'
		WHERE t.TABLE_TYPE = 'BASE TABLE'
		  AND t.AUTO_INCREMENT IS NOT NULL
		  AND LOWER(c.DATA_TYPE) IN ('tinyint','smallint','mediumint','int','integer','bigint')
		  AND t.TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		ORDER BY (
			CAST(t.AUTO_INCREMENT AS DECIMAL(30,6)) /
			CASE LOWER(c.DATA_TYPE)
				WHEN 'tinyint' THEN CASE WHEN LOWER(c.COLUMN_TYPE) LIKE '%unsigned%' THEN 255.0 ELSE 127.0 END
				WHEN 'smallint' THEN CASE WHEN LOWER(c.COLUMN_TYPE) LIKE '%unsigned%' THEN 65535.0 ELSE 32767.0 END
				WHEN 'mediumint' THEN CASE WHEN LOWER(c.COLUMN_TYPE) LIKE '%unsigned%' THEN 16777215.0 ELSE 8388607.0 END
				WHEN 'int' THEN CASE WHEN LOWER(c.COLUMN_TYPE) LIKE '%unsigned%' THEN 4294967295.0 ELSE 2147483647.0 END
				WHEN 'integer' THEN CASE WHEN LOWER(c.COLUMN_TYPE) LIKE '%unsigned%' THEN 4294967295.0 ELSE 2147483647.0 END
				WHEN 'bigint' THEN CASE WHEN LOWER(c.COLUMN_TYPE) LIKE '%unsigned%' THEN 18446744073709551615.0 ELSE 9223372036854775807.0 END
				ELSE NULL
			END
		) DESC, t.TABLE_SCHEMA ASC, t.TABLE_NAME ASC
		LIMIT ?`
	rows, err := db.QueryContext(ctx, query, healthMaxAutoIncTables)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isMySQLAccessDenied(err) {
			return []RawAutoIncRisk{}, makeCheckStatus("auto_increment_saturation", model.DBHealthCheckPermissionDenied, "Permission denied reading auto_increment columns."), nil
		}
		return []RawAutoIncRisk{}, makeCheckStatus("auto_increment_saturation", model.DBHealthCheckUnavailable, "Unable to query auto_increment saturation."), nil
	}
	defer rows.Close()

	out := make([]RawAutoIncRisk, 0)
	for rows.Next() {
		var (
			schemaName, tblName, colName, dataType, colType string
			autoIncVal                                      sql.Null[uint64]
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &colName, &dataType, &colType, &autoIncVal); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBHealthCheckStatus{}, scanErr
			}
			return []RawAutoIncRisk{}, makeCheckStatus("auto_increment_saturation", model.DBHealthCheckUnavailable, "Failed scanning auto_increment saturation."), nil
		}
		if !autoIncVal.Valid {
			continue
		}
		maxVal, pct, ok := ComputeAutoIncSaturation(dataType, colType, autoIncVal.V)
		if !ok {
			continue
		}
		out = append(out, RawAutoIncRisk{
			DatabaseName:  clampIdent(schemaName),
			TableName:     clampIdent(tblName),
			ColumnName:    clampIdent(colName),
			DataType:      strings.ToLower(strings.TrimSpace(dataType)),
			ColumnType:    sanitizeBoundedText(colType, 64),
			CurrentValue:  autoIncVal.V,
			MaxValue:      maxVal,
			SaturationPct: pct,
		})
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(rErr) {
			return nil, model.DBHealthCheckStatus{}, rErr
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SaturationPct != out[j].SaturationPct {
			return out[i].SaturationPct > out[j].SaturationPct
		}
		if out[i].DatabaseName != out[j].DatabaseName {
			return out[i].DatabaseName < out[j].DatabaseName
		}
		return out[i].TableName < out[j].TableName
	})
	return out, makeCheckStatus("auto_increment_saturation", model.DBHealthCheckAvailable, ""), nil
}

func captureMySQLTopTableDDLs(
	ctx context.Context,
	db *sql.DB,
	sizeCheck model.DBHealthCheckStatus,
	sizes []RawTableSizeSample,
	limit int,
) ([]RawTableSchemaCapture, model.DBHealthCheckStatus, error) {
	if sizeCheck.Status != model.DBHealthCheckAvailable && sizeCheck.Status != model.DBHealthCheckPartial {
		return []RawTableSchemaCapture{}, makeCheckStatus(
			"schema_snapshot",
			sizeCheck.Status,
			"Skipped DDL capture because table size discovery did not succeed.",
		), nil
	}
	if limit <= 0 || len(sizes) == 0 {
		return []RawTableSchemaCapture{}, makeCheckStatus("schema_snapshot", model.DBHealthCheckAvailable, ""), nil
	}
	n := len(sizes)
	if n > limit {
		n = limit
	}
	out := make([]RawTableSchemaCapture, 0, n)
	deniedCount := 0
	for i := 0; i < n; i++ {
		if ctx.Err() != nil {
			return nil, model.DBHealthCheckStatus{}, ctx.Err()
		}
		s := sizes[i]
		rawDDL, err := showCreateMySQLTable(ctx, db, s.DatabaseName, s.TableName)
		if err != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
				return nil, model.DBHealthCheckStatus{}, err
			}
			if isMySQLAccessDenied(err) {
				deniedCount++
			}
			continue
		}
		if strings.TrimSpace(rawDDL) != "" {
			out = append(out, RawTableSchemaCapture{
				DatabaseName: s.DatabaseName,
				TableName:    s.TableName,
				RawDDL:       rawDDL,
			})
		}
	}
	if len(out) == 0 && deniedCount > 0 {
		return out, makeCheckStatus("schema_snapshot", model.DBHealthCheckPermissionDenied, "Permission denied executing SHOW CREATE TABLE on user tables."), nil
	}
	if deniedCount > 0 {
		return out, makeCheckStatus("schema_snapshot", model.DBHealthCheckPartial, "SHOW CREATE TABLE denied on one or more user tables."), nil
	}
	return out, makeCheckStatus("schema_snapshot", model.DBHealthCheckAvailable, ""), nil
}

func showCreateMySQLTable(ctx context.Context, db *sql.DB, databaseName, tableName string) (string, error) {
	qDB, err := schemadiff.QuoteMySQLIdent(databaseName)
	if err != nil {
		return "", err
	}
	qTbl, err := schemadiff.QuoteMySQLIdent(tableName)
	if err != nil {
		return "", err
	}
	var gotName, createSQL string
	err = db.QueryRowContext(ctx, fmt.Sprintf("SHOW CREATE TABLE %s.%s", qDB, qTbl)).Scan(&gotName, &createSQL)
	if err != nil {
		return "", err
	}
	return createSQL, nil
}

func clampIdent(s string) string {
	return clampRunes(strings.TrimSpace(s), model.MaxLifecycleIdentLen)
}
