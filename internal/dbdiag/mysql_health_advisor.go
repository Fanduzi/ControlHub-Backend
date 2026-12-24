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

	// 2. Table sizes & InnoDB fragmentation/bloat.
	sizes, sizeCheck, err := queryMySQLTableSizes(ctx, db, true)
	if err != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.TableSizes = sizes
	res.Checks = append(res.Checks, sizeCheck)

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
	captures, ddlCheck, err := captureMySQLTopTableDDLs(ctx, db, sizes, healthMaxSchemaCaptures)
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

	var (
		resolvedDB string
		dataLen    sql.NullInt64
		idxLen     sql.NullInt64
		dataFree   sql.NullInt64
		tblRows    sql.NullInt64
	)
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
	if dbName != "" {
		query += ` AND TABLE_SCHEMA = ?`
		args = append(args, dbName)
	}
	query += ` ORDER BY (COALESCE(DATA_LENGTH, 0) + COALESCE(INDEX_LENGTH, 0)) DESC, TABLE_SCHEMA ASC LIMIT 1`

	err := db.QueryRowContext(ctx, query, args...).Scan(&resolvedDB, &dataLen, &idxLen, &dataFree, &tblRows)
	if err != nil {
		if err == sql.ErrNoRows {
			return SingleTableCaptureResult{
				CapturedAt:   now,
				DatabaseName: dbName,
				TableName:    tblName,
			}, nil
		}
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		return SingleTableCaptureResult{}, err
	}

	sample := buildMySQLTableSizeSample(resolvedDB, tblName, dataLen.Int64, idxLen.Int64, dataFree.Int64, tblRows.Int64, includeDataFree)
	rawDDL, ddlErr := showCreateMySQLTable(ctx, db, resolvedDB, tblName)
	if ddlErr != nil && (ctx.Err() != nil || isMySQLTransportOrTimeoutError(ddlErr)) {
		return SingleTableCaptureResult{}, ErrTargetUnreachable
	}

	return SingleTableCaptureResult{
		CapturedAt:   now,
		DatabaseName: resolvedDB,
		TableName:    tblName,
		SizeSample:   &sample,
		RawDDL:       rawDDL,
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
	return out, makeCheckStatus("unused_indexes", model.DBHealthCheckAvailable, ""), nil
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
	rows, err := db.QueryContext(ctx, query, healthMaxStatisticsRows)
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
		cols = append(cols, RawIndexColumn{
			DatabaseName: clampIdent(schemaName),
			TableName:    clampIdent(tblName),
			IndexName:    clampIdent(idxName),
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
	return FindRedundantIndexes(cols), makeCheckStatus("redundant_indexes", model.DBHealthCheckAvailable, ""), nil
}

// FindRedundantIndexes detects strictly redundant / leftmost-prefix-covered
// indexes while NEVER suggesting dropping a PRIMARY KEY or a UNIQUE constraint
// that is not fully enforced by another PRIMARY/UNIQUE index on the exact same
// key columns.
func FindRedundantIndexes(rows []RawIndexColumn) []RawRedundantIndex {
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
			def = &idxDef{
				dbName:    r.DatabaseName,
				tblName:   r.TableName,
				indexName: r.IndexName,
				isPrimary: strings.EqualFold(r.IndexName, "PRIMARY"),
				nonUnique: r.NonUnique,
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
			if !strings.EqualFold(cand.cols[i].name, cover.cols[i].name) {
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
		  AND t.TABLE_SCHEMA NOT IN ` + mysqlSystemSchemasSQL + `
		ORDER BY t.AUTO_INCREMENT DESC, t.TABLE_SCHEMA ASC, t.TABLE_NAME ASC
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
	sizes []RawTableSizeSample,
	limit int,
) ([]RawTableSchemaCapture, model.DBHealthCheckStatus, error) {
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
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > model.MaxLifecycleIdentLen {
		return trimmed[:model.MaxLifecycleIdentLen]
	}
	return trimmed
}
