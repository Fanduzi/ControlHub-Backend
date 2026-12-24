package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
)

// CollectHealthProfile opens one host/port-pinned read-only PostgreSQL
// connection and reuses the PostgreSQL Maintenance Advisor queries (bloat/dead
// tuples, missing PK/unique key, unused indexes, XID wraparound, idle-in-tx)
// plus redundant index detection, sequence headroom, table data/index sizes,
// and pg_catalog canonical CREATE TABLE synthesis via schemadiff.RenderCreateTable.
func (c *PGCollector) CollectHealthProfile(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (RawHealthProfileCollectResult, error) {
	now := c.now().UTC().Truncate(time.Microsecond)
	conn, err := c.openConn(ctx, rawDSN, policy, &pin, true)
	if err != nil {
		return RawHealthProfileCollectResult{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	info, err := DetectPGServerInfo(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	privs, pErr := InspectPGPrivileges(ctx, conn)
	if pErr != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction {
		assessment := EvaluatePGPrivilegeAssessment(privs, model.DBDiagCredKindDiagnosticRO)
		if assessment.Overprivileged || assessment.Indeterminate {
			return RawHealthProfileCollectResult{}, ErrCredentialOverprivileged
		}
	}
	hasStatsRole := privs.HasReadAllStats || privs.HasMonitor || privs.RolSuper

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SET LOCAL default_transaction_read_only = on`); err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}

	res := RawHealthProfileCollectResult{
		Server:                  info,
		CapturedAt:              now,
		Checks:                  make([]model.DBHealthCheckStatus, 0, 7),
		MissingPrimaryKeyTables: []RawMissingPKTable{},
		TableSizes:              []RawTableSizeSample{},
		UnusedIndexes:           []RawUnusedIndex{},
		RedundantIndexes:        []RawRedundantIndex{},
		AutoIncRisks:            []RawAutoIncRisk{},
		SchemaCaptures:          []RawTableSchemaCapture{},
	}

	trackCountsOn, err := collectPGTrackCountsEnabledTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}

	// 1 & 2. Table sizes, dead-tuple bloat, full-database storage total, and missing PK/unique key.
	pgSizes, missingPK, sizeCheck, pkCheck, err := collectPGHealthTablesTx(ctx, tx, trackCountsOn)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.TableSizes = pgSizes
	res.MissingPrimaryKeyTables = missingPK
	res.Checks = append(res.Checks, pkCheck, sizeCheck)
	if sizeCheck.Status == model.DBHealthCheckAvailable || sizeCheck.Status == model.DBHealthCheckPartial {
		totalStorage, totErr := collectPGTotalUserStorageTx(ctx, tx)
		if totErr != nil || ctx.Err() != nil {
			return RawHealthProfileCollectResult{}, ErrTargetUnreachable
		}
		res.TotalUserStorage = totalStorage
	}

	// 3. Unused indexes (reusing pg_maintenance_advisor query with honest availability status).
	if !trackCountsOn {
		res.Checks = append(res.Checks, makeCheckStatus("unused_indexes", model.DBHealthCheckUnavailable, "PostgreSQL track_counts is off; index scan statistics are disabled."))
	} else {
		unusedRaw, unusedCheck, uErr := collectPGUnusedIndexesWithCheckTx(ctx, tx)
		if uErr != nil || ctx.Err() != nil {
			return RawHealthProfileCollectResult{}, ErrTargetUnreachable
		}
		for _, u := range unusedRaw {
			if isPGSystemSchemaName(u.SchemaName) || u.IsPrimary || u.IsUnique || u.IsPartition {
				continue
			}
			sz := u.IndexSizeBytes
			res.UnusedIndexes = append(res.UnusedIndexes, RawUnusedIndex{
				DatabaseName:   u.SchemaName,
				TableName:      u.TableName,
				IndexName:      u.IndexName,
				IndexSizeBytes: &sz,
			})
		}
		res.Checks = append(res.Checks, unusedCheck)
	}

	// 4. Redundant / prefix-covered indexes from pg_index + pg_attribute.
	redundant, redCheck, err := collectPGRedundantIndexesTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.RedundantIndexes = redundant
	res.Checks = append(res.Checks, redCheck)

	// 5. Sequence headroom saturation from pg_catalog.pg_sequences (PG 10+).
	seqRisks, seqCheck, err := collectPGSequenceSaturationTx(ctx, tx)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.AutoIncRisks = seqRisks
	res.Checks = append(res.Checks, seqCheck)

	// 6. XID / MultiXact freeze age & idle-in-tx (reusing pg_maintenance_advisor with honest status).
	xidHealth, xidCheck, xErr := collectPGXIDHealthWithCheckTx(ctx, tx)
	if xErr != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.PGXIDHealth = xidHealth
	res.Checks = append(res.Checks, xidCheck)

	idleInTx, iErr := collectPGIdleInTxTx(ctx, tx, hasStatsRole)
	if iErr != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.PGIdleInTx = idleInTx

	// 7. Bounded canonical CREATE TABLE synthesis from pg_catalog for top tables.
	captures, ddlCheck, err := capturePGTopTableDDLsTx(ctx, tx, sizeCheck, pgSizes, healthMaxSchemaCaptures)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.SchemaCaptures = captures
	res.Checks = append(res.Checks, ddlCheck)

	return res, nil
}

// CollectSingleTableSnapshot captures bounded size + canonical pg_catalog DDL
// for a single PostgreSQL table (used by GET /databases/{id}/tables/lifecycle?refresh=true).
func (c *PGCollector) CollectSingleTableSnapshot(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	schemaName, tableName string,
) (SingleTableCaptureResult, error) {
	now := c.now().UTC().Truncate(time.Microsecond)
	conn, err := c.openConn(ctx, rawDSN, policy, &pin, true)
	if err != nil {
		return SingleTableCaptureResult{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	privs, pErr := InspectPGPrivileges(ctx, conn)
	if pErr != nil || ctx.Err() != nil {
		return SingleTableCaptureResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction {
		assessment := EvaluatePGPrivilegeAssessment(privs, model.DBDiagCredKindDiagnosticRO)
		if assessment.Overprivileged || assessment.Indeterminate {
			return SingleTableCaptureResult{}, ErrCredentialOverprivileged
		}
	}

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil || ctx.Err() != nil {
		return SingleTableCaptureResult{}, ErrTargetUnreachable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, `SET LOCAL default_transaction_read_only = on`); err != nil || ctx.Err() != nil {
		return SingleTableCaptureResult{}, ErrTargetUnreachable
	}

	resolvedSchema := strings.TrimSpace(schemaName)
	tblName := strings.TrimSpace(tableName)
	if dot := strings.LastIndexByte(resolvedSchema, '.'); dot > 0 && dot < len(resolvedSchema)-1 {
		resolvedSchema = strings.TrimSpace(resolvedSchema[dot+1:])
	}

	type pgSingleMatch struct {
		oid       uint32
		schema    string
		dataBytes int64
		idxBytes  int64
		liveTup   int64
		deadTup   int64
	}
	var (
		rows pgx.Rows
		qErr error
	)
	if resolvedSchema != "" {
		rows, qErr = tx.Query(ctx, `
			SELECT c.oid,
			       n.nspname::text,
			       GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid), 0), 0)::bigint,
			       GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid), 0), 0)::bigint,
			       GREATEST(COALESCE(s.n_live_tup, 0), 0)::bigint,
			       GREATEST(COALESCE(s.n_dead_tup, 0), 0)::bigint
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			LEFT JOIN pg_catalog.pg_stat_user_tables s ON s.relid = c.oid
			WHERE c.relkind IN ('r', 'p')
			  AND n.nspname = $1
			  AND c.relname = $2
			  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND NOT pg_catalog.starts_with(n.nspname, 'pg_toast')
			  AND NOT pg_catalog.starts_with(n.nspname, 'pg_temp')
			LIMIT 1
		`, resolvedSchema, tblName)
	} else {
		rows, qErr = tx.Query(ctx, `
			SELECT c.oid,
			       n.nspname::text,
			       GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid), 0), 0)::bigint,
			       GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid), 0), 0)::bigint,
			       GREATEST(COALESCE(s.n_live_tup, 0), 0)::bigint,
			       GREATEST(COALESCE(s.n_dead_tup, 0), 0)::bigint
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			LEFT JOIN pg_catalog.pg_stat_user_tables s ON s.relid = c.oid
			WHERE c.relkind IN ('r', 'p')
			  AND c.relname = $1
			  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND NOT pg_catalog.starts_with(n.nspname, 'pg_toast')
			  AND NOT pg_catalog.starts_with(n.nspname, 'pg_temp')
			ORDER BY n.nspname COLLATE "C" ASC
			LIMIT 2
		`, tblName)
	}
	if qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		return SingleTableCaptureResult{}, qErr
	}
	defer rows.Close()

	matches := make([]pgSingleMatch, 0, 2)
	for rows.Next() {
		var m pgSingleMatch
		if scanErr := rows.Scan(&m.oid, &m.schema, &m.dataBytes, &m.idxBytes, &m.liveTup, &m.deadTup); scanErr != nil {
			if ctx.Err() != nil || isPGTransportOrTimeoutError(scanErr) {
				return SingleTableCaptureResult{}, ErrTargetUnreachable
			}
			return SingleTableCaptureResult{}, scanErr
		}
		matches = append(matches, m)
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(rErr) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		return SingleTableCaptureResult{}, rErr
	}
	rows.Close()

	if len(matches) == 0 {
		return SingleTableCaptureResult{
			CapturedAt:   now,
			DatabaseName: resolvedSchema,
			TableName:    tblName,
		}, nil
	}
	if resolvedSchema == "" && len(matches) > 1 {
		return SingleTableCaptureResult{}, fmt.Errorf("%w: table %q matches multiple PostgreSQL schemas (%s, %s)", ErrAmbiguousTableDatabase, tblName, matches[0].schema, matches[1].schema)
	}

	m := matches[0]
	sample := buildPGTableSizeSample(m.schema, tblName, nonNegUint64(m.dataBytes), nonNegUint64(m.idxBytes), nonNegUint64(m.liveTup), nonNegUint64(m.deadTup), true)
	rawDDL, ddlErr := synthesizePGCreateTableTx(ctx, tx, m.oid, m.schema, tblName)
	var ddlReason string
	if ddlErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(ddlErr) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		if isPGPermissionDenied(ddlErr) {
			ddlReason = "Permission denied reading pg_catalog metadata for canonical DDL synthesis during single-table refresh."
		} else {
			ddlReason = "Unable to synthesize canonical PostgreSQL DDL during single-table refresh."
		}
	}

	return SingleTableCaptureResult{
		CapturedAt:           now,
		DatabaseName:         m.schema,
		TableName:            tblName,
		SizeSample:           &sample,
		RawDDL:               rawDDL,
		DDLUnavailableReason: ddlReason,
	}, nil
}

func buildPGTableSizeSample(schemaName, tblName string, dataBytes, indexBytes, liveTup, deadTup uint64, trackCountsOn bool) RawTableSizeSample {
	sample := RawTableSizeSample{
		DatabaseName:  clampPGIdentLen(schemaName),
		TableName:     clampPGIdentLen(tblName),
		DataBytes:     dataBytes,
		IndexBytes:    indexBytes,
		EstimatedRows: liveTup,
	}
	if trackCountsOn && (liveTup+deadTup) > 0 {
		ratio := model.ComputePGDeadTupleRatioPct(liveTup, deadTup)
		if ratio > 100 {
			ratio = 100
		}
		sample.BloatRatioPct = &ratio
		estDeadBytes := uint64(math.Round(float64(dataBytes) * (ratio / 100.0)))
		sample.FreeOrDeadBytes = &estDeadBytes
	}
	return sample
}

func collectPGHealthTablesTx(
	ctx context.Context,
	tx pgx.Tx,
	trackCountsOn bool,
) ([]RawTableSizeSample, []RawMissingPKTable, model.DBHealthCheckStatus, model.DBHealthCheckStatus, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, nil, model.DBHealthCheckStatus{}, model.DBHealthCheckStatus{}, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, `
		SELECT COALESCE(n.nspname::text, ''),
		       COALESCE(c.relname::text, ''),
		       GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid), 0), 0)::bigint,
		       GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid), 0), 0)::bigint,
		       GREATEST(COALESCE(s.n_live_tup, 0), 0)::bigint,
		       GREATEST(COALESCE(s.n_dead_tup, 0), 0)::bigint,
		       EXISTS (
		           SELECT 1
		           FROM pg_catalog.pg_index i
		           WHERE i.indrelid = c.oid
		             AND i.indisvalid
		             AND i.indisready
		             AND i.indisprimary
		       )
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		LEFT JOIN pg_catalog.pg_stat_user_tables s ON s.relid = c.oid
		WHERE c.relkind IN ('r', 'p')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(n.nspname, 'pg_toast')
		  AND NOT pg_catalog.starts_with(n.nspname, 'pg_temp')
		ORDER BY GREATEST(COALESCE(pg_catalog.pg_total_relation_size(c.oid), 0), 0) DESC,
		         n.nspname COLLATE "C" ASC,
		         c.relname COLLATE "C" ASC
		LIMIT $1
	`, healthMaxTableSizes)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, nil, model.DBHealthCheckStatus{}, model.DBHealthCheckStatus{}, err
		}
		if isPGPermissionDenied(err) {
			return []RawTableSizeSample{}, []RawMissingPKTable{},
				makeCheckStatus("table_sizes_and_bloat", model.DBHealthCheckPermissionDenied, "Permission denied reading pg_class / pg_stat_user_tables."),
				makeCheckStatus("missing_primary_key", model.DBHealthCheckPermissionDenied, "Permission denied reading pg_index."),
				nil
		}
		return []RawTableSizeSample{}, []RawMissingPKTable{},
			makeCheckStatus("table_sizes_and_bloat", model.DBHealthCheckUnavailable, "Unable to query PostgreSQL table sizes."),
			makeCheckStatus("missing_primary_key", model.DBHealthCheckUnavailable, "Unable to query PostgreSQL primary keys."),
			nil
	}
	defer rows.Close()

	sizes := make([]RawTableSizeSample, 0, 32)
	missingPK := make([]RawMissingPKTable, 0)
	for rows.Next() {
		var (
			schemaName, tblName             string
			dataBytes, idxBytes, live, dead int64
			hasPK                           bool
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &dataBytes, &idxBytes, &live, &dead, &hasPK); scanErr != nil {
			return nil, nil, model.DBHealthCheckStatus{}, model.DBHealthCheckStatus{}, scanErr
		}
		if isPGSystemSchemaName(schemaName) {
			continue
		}
		d := nonNegUint64(dataBytes)
		ix := nonNegUint64(idxBytes)
		lv := nonNegUint64(live)
		dd := nonNegUint64(dead)
		sizes = append(sizes, buildPGTableSizeSample(schemaName, tblName, d, ix, lv, dd, trackCountsOn))
		if !hasPK {
			missingPK = append(missingPK, RawMissingPKTable{
				DatabaseName:  clampPGIdentLen(schemaName),
				TableName:     clampPGIdentLen(tblName),
				EstimatedRows: lv,
				TotalBytes:    d + ix,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, model.DBHealthCheckStatus{}, model.DBHealthCheckStatus{}, err
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, nil, model.DBHealthCheckStatus{}, model.DBHealthCheckStatus{}, err
	}

	sizeCheck := makeCheckStatus("table_sizes_and_bloat", model.DBHealthCheckAvailable, "")
	if !trackCountsOn {
		sizeCheck = makeCheckStatus("table_sizes_and_bloat", model.DBHealthCheckPartial, "track_counts is off; dead-tuple bloat ratio is unavailable while table sizes are measured.")
	}
	return sizes, missingPK, sizeCheck, makeCheckStatus("missing_primary_key", model.DBHealthCheckAvailable, ""), nil
}

// collectPGTotalUserStorageTx sums pg_table_size, pg_indexes_size, and
// pg_total_relation_size across all user ordinary/materialized relations
// (relkind IN ('r','m')) so targets with >200 tables are never under-counted.
func collectPGTotalUserStorageTx(ctx context.Context, tx pgx.Tx) (*RawTargetStorageTotal, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	var dataBytes, indexBytes, totalBytes int64
	if qErr := sub.QueryRow(ctx, `
		SELECT GREATEST(COALESCE(SUM(GREATEST(COALESCE(pg_catalog.pg_table_size(c.oid), 0), 0)), 0), 0)::bigint,
		       GREATEST(COALESCE(SUM(GREATEST(COALESCE(pg_catalog.pg_indexes_size(c.oid), 0), 0)), 0), 0)::bigint,
		       GREATEST(COALESCE(SUM(GREATEST(COALESCE(pg_catalog.pg_total_relation_size(c.oid), 0), 0)), 0), 0)::bigint
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'm')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(n.nspname, 'pg_toast')
		  AND NOT pg_catalog.starts_with(n.nspname, 'pg_temp')
	`).Scan(&dataBytes, &indexBytes, &totalBytes); qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return nil, qErr
		}
		return nil, nil
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, err
	}
	d := nonNegUint64(dataBytes)
	ix := nonNegUint64(indexBytes)
	tot := nonNegUint64(totalBytes)
	if tot == 0 && (d+ix) > 0 {
		tot = d + ix
	}
	return &RawTargetStorageTotal{
		DataBytes:  d,
		IndexBytes: ix,
		TotalBytes: tot,
	}, nil
}

func collectPGRedundantIndexesTx(ctx context.Context, tx pgx.Tx) ([]RawRedundantIndex, model.DBHealthCheckStatus, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, `
		SELECT n.nspname::text,
		       t.relname::text,
		       ic.relname::text,
		       i.indisprimary,
		       i.indisunique,
		       am.amname::text,
		       k.ord::int,
		       COALESCE(a.attname::text, '')
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class t ON t.oid = i.indrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_catalog.pg_am am ON am.oid = ic.relam
		CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
		LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum AND NOT a.attisdropped
		WHERE t.relkind IN ('r', 'p')
		  AND i.indisvalid
		  AND i.indisready
		  AND i.indpred IS NULL
		  AND k.ord <= i.indnkeyatts
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(n.nspname, 'pg_toast')
		  AND NOT pg_catalog.starts_with(n.nspname, 'pg_temp')
		ORDER BY n.nspname COLLATE "C" ASC, t.relname COLLATE "C" ASC, ic.relname COLLATE "C" ASC, k.ord ASC
		LIMIT $1
	`, healthMaxStatisticsRows+1)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isPGPermissionDenied(err) {
			return []RawRedundantIndex{}, makeCheckStatus("redundant_indexes", model.DBHealthCheckPermissionDenied, "Permission denied reading pg_index."), nil
		}
		return []RawRedundantIndex{}, makeCheckStatus("redundant_indexes", model.DBHealthCheckUnavailable, "Unable to query PostgreSQL index definitions."), nil
	}
	defer rows.Close()

	cols := make([]RawIndexColumn, 0, 128)
	for rows.Next() {
		var (
			schemaName, tblName, idxName, amName, colName string
			isPrimary, isUnique                           bool
			ord                                           int
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &idxName, &isPrimary, &isUnique, &amName, &ord, &colName); scanErr != nil {
			return nil, model.DBHealthCheckStatus{}, scanErr
		}
		if isPGSystemSchemaName(schemaName) {
			continue
		}
		cols = append(cols, RawIndexColumn{
			DatabaseName: clampPGIdentLen(schemaName),
			TableName:    clampPGIdentLen(tblName),
			IndexName:    clampPGIdentLen(idxName),
			IsPrimary:    isPrimary,
			NonUnique:    !isUnique && !isPrimary,
			SeqInIndex:   ord,
			ColumnName:   clampPGIdentLen(colName),
			IndexType:    strings.ToUpper(strings.TrimSpace(amName)),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, model.DBHealthCheckStatus{}, err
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
	return FindRedundantIndexesForEngine(model.DBDiagEnginePostgreSQL, trimmedCols), check, nil
}

func collectPGSequenceSaturationTx(ctx context.Context, tx pgx.Tx) ([]RawAutoIncRisk, model.DBHealthCheckStatus, error) {
	sub, err := tx.Begin(ctx)
	if err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	defer func() { _ = sub.Rollback(context.Background()) }()

	rows, err := sub.Query(ctx, `
		SELECT COALESCE(s.schemaname::text, ''),
		       COALESCE(t.relname::text, s.sequencename::text),
		       COALESCE(a.attname::text, s.sequencename::text),
		       COALESCE(s.data_type::text, 'bigint'),
		       s.last_value,
		       s.max_value
		FROM pg_catalog.pg_sequences s
		JOIN pg_catalog.pg_namespace n ON n.nspname = s.schemaname
		JOIN pg_catalog.pg_class sc ON sc.relnamespace = n.oid AND sc.relname = s.sequencename
		LEFT JOIN pg_catalog.pg_depend d ON d.objid = sc.oid AND d.deptype IN ('a', 'i')
		LEFT JOIN pg_catalog.pg_class t ON t.oid = d.refobjid
		LEFT JOIN pg_catalog.pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid AND NOT a.attisdropped
		WHERE s.last_value IS NOT NULL
		  AND s.max_value > 0
		  AND s.increment_by > 0
		  AND NOT s.cycle
		  AND s.schemaname NOT IN ('pg_catalog', 'information_schema')
		  AND NOT pg_catalog.starts_with(s.schemaname, 'pg_toast')
		  AND NOT pg_catalog.starts_with(s.schemaname, 'pg_temp')
		ORDER BY (s.last_value::numeric / s.max_value::numeric) DESC
		LIMIT $1
	`, healthMaxAutoIncTables)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, model.DBHealthCheckStatus{}, err
		}
		if isPGPermissionDenied(err) {
			return []RawAutoIncRisk{}, makeCheckStatus("auto_increment_saturation", model.DBHealthCheckPermissionDenied, "Permission denied reading pg_catalog.pg_sequences."), nil
		}
		return []RawAutoIncRisk{}, makeCheckStatus("auto_increment_saturation", model.DBHealthCheckUnavailable, "Unable to query PostgreSQL sequence headroom."), nil
	}
	defer rows.Close()

	out := make([]RawAutoIncRisk, 0)
	for rows.Next() {
		var (
			schemaName, tblName, colName, dataType string
			lastVal, maxVal                        sql.NullInt64
		)
		if scanErr := rows.Scan(&schemaName, &tblName, &colName, &dataType, &lastVal, &maxVal); scanErr != nil {
			return nil, model.DBHealthCheckStatus{}, scanErr
		}
		if !lastVal.Valid || !maxVal.Valid || maxVal.Int64 <= 0 || lastVal.Int64 < 0 {
			continue
		}
		pct := model.RoundTwoDecimals(math.Min(100.0, math.Max(0.0, (float64(lastVal.Int64)/float64(maxVal.Int64))*100.0)))
		out = append(out, RawAutoIncRisk{
			DatabaseName:  clampPGIdentLen(schemaName),
			TableName:     clampPGIdentLen(tblName),
			ColumnName:    clampPGIdentLen(colName),
			DataType:      strings.ToLower(strings.TrimSpace(dataType)),
			ColumnType:    sanitizeBoundedText(dataType, 64),
			CurrentValue:  uint64(lastVal.Int64),
			MaxValue:      uint64(maxVal.Int64),
			SaturationPct: pct,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	if err := sub.Commit(ctx); err != nil {
		return nil, model.DBHealthCheckStatus{}, err
	}
	return out, makeCheckStatus("auto_increment_saturation", model.DBHealthCheckAvailable, ""), nil
}

func capturePGTopTableDDLsTx(
	ctx context.Context,
	tx pgx.Tx,
	sizeCheck model.DBHealthCheckStatus,
	sizes []RawTableSizeSample,
	limit int,
) ([]RawTableSchemaCapture, model.DBHealthCheckStatus, error) {
	if sizeCheck.Status != model.DBHealthCheckAvailable && sizeCheck.Status != model.DBHealthCheckPartial {
		return []RawTableSchemaCapture{}, makeCheckStatus(
			"schema_snapshot",
			sizeCheck.Status,
			"Skipped DDL synthesis because table size discovery did not succeed.",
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
		sub, err := tx.Begin(ctx)
		if err != nil {
			return nil, model.DBHealthCheckStatus{}, err
		}
		var oid uint32
		err = sub.QueryRow(ctx, `
			SELECT c.oid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p')
			LIMIT 1
		`, s.DatabaseName, s.TableName).Scan(&oid)
		if err != nil {
			_ = sub.Rollback(context.Background())
			if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
				return nil, model.DBHealthCheckStatus{}, err
			}
			if isPGPermissionDenied(err) {
				deniedCount++
			}
			continue
		}
		ddl, ddlErr := synthesizePGCreateTableTx(ctx, sub, oid, s.DatabaseName, s.TableName)
		if ddlErr != nil {
			_ = sub.Rollback(context.Background())
			if ctx.Err() != nil || isPGTransportOrTimeoutError(ddlErr) {
				return nil, model.DBHealthCheckStatus{}, ddlErr
			}
			if isPGPermissionDenied(ddlErr) {
				deniedCount++
			}
			continue
		}
		_ = sub.Commit(ctx)
		if strings.TrimSpace(ddl) != "" {
			out = append(out, RawTableSchemaCapture{
				DatabaseName: s.DatabaseName,
				TableName:    s.TableName,
				RawDDL:       ddl,
			})
		}
	}
	if len(out) == 0 && deniedCount > 0 {
		return out, makeCheckStatus("schema_snapshot", model.DBHealthCheckPermissionDenied, "Permission denied reading pg_catalog metadata for canonical DDL synthesis."), nil
	}
	if deniedCount > 0 {
		return out, makeCheckStatus("schema_snapshot", model.DBHealthCheckPartial, "Canonical DDL synthesis denied on one or more user tables."), nil
	}
	return out, makeCheckStatus("schema_snapshot", model.DBHealthCheckAvailable, ""), nil
}

type pgCanonicalColumnDef struct {
	AttNum        int
	Name          string
	FormattedType string
	NotNull       bool
	DefaultExpr   string
	Identity      string
	Generated     string
	Comment       string
}

type pgCanonicalConstraintDef struct {
	Name       string
	Type       string
	Definition string
}

// synthesizePGCreateTableTx renders a deterministic canonical PostgreSQL
// CREATE TABLE statement directly from pg_catalog metadata, preserving exact
// DEFAULT expressions (e.g., DEFAULT 1 vs DEFAULT 2), GENERATED ALWAYS AS (...)
// STORED expressions, format_type(...), NOT NULL, table constraints, secondary
// index definitions (pg_get_indexdef), and table/column comments.
func synthesizePGCreateTableTx(ctx context.Context, tx pgx.Tx, relOID uint32, schemaName, tableName string) (string, error) {
	var tblComment sql.NullString
	if err := tx.QueryRow(ctx, `SELECT pg_catalog.obj_description($1::oid, 'pg_class')`, relOID).Scan(&tblComment); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return "", err
		}
	}

	colRows, err := tx.Query(ctx, `
		SELECT a.attnum::int,
		       a.attname::text,
		       pg_catalog.format_type(a.atttypid, a.atttypmod),
		       a.attnotnull,
		       COALESCE(pg_catalog.pg_get_expr(ad.adbin, ad.adrelid), ''),
		       COALESCE(a.attidentity::text, ''),
		       COALESCE(a.attgenerated::text, ''),
		       COALESCE(pg_catalog.col_description($1::oid, a.attnum), '')
		FROM pg_catalog.pg_attribute a
		LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		WHERE a.attrelid = $1::oid
		  AND a.attnum > 0
		  AND NOT a.attisdropped
		ORDER BY a.attnum ASC
		LIMIT $2
	`, relOID, schemadiff.MaxColumnsPerTable)
	if err != nil {
		return "", err
	}
	defer colRows.Close()

	cols := make([]pgCanonicalColumnDef, 0, 16)
	for colRows.Next() {
		var c pgCanonicalColumnDef
		if scanErr := colRows.Scan(&c.AttNum, &c.Name, &c.FormattedType, &c.NotNull, &c.DefaultExpr, &c.Identity, &c.Generated, &c.Comment); scanErr != nil {
			return "", scanErr
		}
		cols = append(cols, c)
	}
	if err := colRows.Err(); err != nil {
		return "", err
	}
	colRows.Close()

	conRows, err := tx.Query(ctx, `
		SELECT conname::text,
		       contype::text,
		       pg_catalog.pg_get_constraintdef(oid, true)
		FROM pg_catalog.pg_constraint
		WHERE conrelid = $1::oid
		  AND contype IN ('p', 'u', 'c', 'f', 'x')
		ORDER BY CASE contype
		             WHEN 'p' THEN 0
		             WHEN 'u' THEN 1
		             WHEN 'c' THEN 2
		             WHEN 'f' THEN 3
		             ELSE 4
		         END ASC,
		         conname COLLATE "C" ASC
		LIMIT 256
	`, relOID)
	if err != nil {
		return "", err
	}
	defer conRows.Close()

	constraints := make([]pgCanonicalConstraintDef, 0, 8)
	for conRows.Next() {
		var con pgCanonicalConstraintDef
		if scanErr := conRows.Scan(&con.Name, &con.Type, &con.Definition); scanErr != nil {
			return "", scanErr
		}
		constraints = append(constraints, con)
	}
	if err := conRows.Err(); err != nil {
		return "", err
	}
	conRows.Close()

	idxRows, err := tx.Query(ctx, `
		SELECT pg_catalog.pg_get_indexdef(i.indexrelid)
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = $1::oid
		  AND i.indisvalid
		  AND i.indisready
		  AND NOT EXISTS (
		      SELECT 1
		      FROM pg_catalog.pg_constraint c
		      WHERE c.conrelid = i.indrelid
		        AND c.conindid = i.indexrelid
		  )
		ORDER BY ic.relname COLLATE "C" ASC
		LIMIT $2
	`, relOID, schemadiff.MaxIndexesPerTable)
	if err != nil {
		return "", err
	}
	defer idxRows.Close()

	indexDefs := make([]string, 0, 8)
	for idxRows.Next() {
		var def string
		if scanErr := idxRows.Scan(&def); scanErr != nil {
			return "", scanErr
		}
		if trimmed := strings.TrimSpace(def); trimmed != "" {
			indexDefs = append(indexDefs, trimmed)
		}
	}
	if err := idxRows.Err(); err != nil {
		return "", err
	}
	idxRows.Close()

	return renderPGCanonicalCreateTable(schemaName, tableName, tblComment.String, cols, constraints, indexDefs)
}

func renderPGCanonicalCreateTable(
	schemaName, tableName, tableComment string,
	cols []pgCanonicalColumnDef,
	constraints []pgCanonicalConstraintDef,
	indexDefs []string,
) (string, error) {
	qTbl, err := schemadiff.QuotePGIdent(tableName)
	if err != nil {
		return "", err
	}
	tableRef := qTbl
	if strings.TrimSpace(schemaName) != "" {
		qSch, sErr := schemadiff.QuotePGIdent(schemaName)
		if sErr != nil {
			return "", sErr
		}
		tableRef = qSch + "." + qTbl
	}

	bodyLines := make([]string, 0, len(cols)+len(constraints))
	for _, c := range cols {
		qCol, cErr := schemadiff.QuotePGIdent(c.Name)
		if cErr != nil {
			return "", cErr
		}
		var lb strings.Builder
		lb.WriteString("  ")
		lb.WriteString(qCol)
		lb.WriteByte(' ')
		lb.WriteString(strings.TrimSpace(c.FormattedType))

		ident := strings.ToLower(strings.TrimSpace(c.Identity))
		gen := strings.ToLower(strings.TrimSpace(c.Generated))
		defExpr := strings.TrimSpace(c.DefaultExpr)
		switch {
		case ident == "a":
			lb.WriteString(" GENERATED ALWAYS AS IDENTITY")
		case ident == "d":
			lb.WriteString(" GENERATED BY DEFAULT AS IDENTITY")
		case gen == "s" && defExpr != "":
			lb.WriteString(" GENERATED ALWAYS AS (")
			lb.WriteString(defExpr)
			lb.WriteString(") STORED")
		case gen != "" && defExpr != "":
			lb.WriteString(" GENERATED ALWAYS AS (")
			lb.WriteString(defExpr)
			lb.WriteString(")")
		case defExpr != "":
			lb.WriteString(" DEFAULT ")
			lb.WriteString(defExpr)
		}
		if c.NotNull {
			lb.WriteString(" NOT NULL")
		}
		bodyLines = append(bodyLines, lb.String())
	}

	for _, con := range constraints {
		qCon, cErr := schemadiff.QuotePGIdent(con.Name)
		if cErr != nil {
			return "", cErr
		}
		conDef := strings.TrimSpace(con.Definition)
		if conDef == "" {
			continue
		}
		bodyLines = append(bodyLines, fmt.Sprintf("  CONSTRAINT %s %s", qCon, conDef))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (\n", tableRef)
	b.WriteString(strings.Join(bodyLines, ",\n"))
	b.WriteString("\n);")

	for _, idxDef := range indexDefs {
		b.WriteByte('\n')
		b.WriteString(strings.TrimSuffix(strings.TrimSpace(idxDef), ";"))
		b.WriteByte(';')
	}

	if tc := strings.TrimSpace(tableComment); tc != "" {
		fmt.Fprintf(&b, "\nCOMMENT ON TABLE %s IS %s;", tableRef, quotePGSQLLiteral(tc))
	}
	for _, c := range cols {
		if cc := strings.TrimSpace(c.Comment); cc != "" {
			if qCol, cErr := schemadiff.QuotePGIdent(c.Name); cErr == nil {
				fmt.Fprintf(&b, "\nCOMMENT ON COLUMN %s.%s IS %s;", tableRef, qCol, quotePGSQLLiteral(cc))
			}
		}
	}
	return b.String(), nil
}

func quotePGSQLLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
