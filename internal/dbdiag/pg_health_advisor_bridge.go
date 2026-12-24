package dbdiag

import (
	"context"
	"database/sql"
	"math"
	"sort"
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

	// 1 & 2. Table sizes, dead-tuple bloat, and missing PK/unique key.
	pgSizes, missingPK, sizeCheck, pkCheck, err := collectPGHealthTablesTx(ctx, tx, trackCountsOn)
	if err != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.TableSizes = pgSizes
	res.MissingPrimaryKeyTables = missingPK
	res.Checks = append(res.Checks, pkCheck, sizeCheck)

	// 3. Unused indexes (reusing pg_maintenance_advisor query).
	if !trackCountsOn {
		res.Checks = append(res.Checks, makeCheckStatus("unused_indexes", model.DBHealthCheckUnavailable, "PostgreSQL track_counts is off; index scan statistics are disabled."))
	} else {
		unusedRaw, uErr := collectPGUnusedIndexesTx(ctx, tx)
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
		res.Checks = append(res.Checks, makeCheckStatus("unused_indexes", model.DBHealthCheckAvailable, ""))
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

	// 6. XID / MultiXact freeze age & idle-in-tx (reusing pg_maintenance_advisor).
	xidHealth, xErr := collectPGXIDHealthTx(ctx, tx)
	if xErr != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.PGXIDHealth = xidHealth
	res.Checks = append(res.Checks, makeCheckStatus("pg_xid_wraparound", model.DBHealthCheckAvailable, ""))

	idleInTx, iErr := collectPGIdleInTxTx(ctx, tx, hasStatsRole)
	if iErr != nil || ctx.Err() != nil {
		return RawHealthProfileCollectResult{}, ErrTargetUnreachable
	}
	res.PGIdleInTx = idleInTx

	// 7. Bounded canonical CREATE TABLE synthesis from pg_catalog for top tables.
	captures, ddlCheck, err := capturePGTopTableDDLsTx(ctx, tx, pgSizes, healthMaxSchemaCaptures)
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
		resolvedSchema = resolvedSchema[dot+1:]
	}
	if resolvedSchema == "" {
		resolvedSchema = "public"
	}

	var (
		oid                 uint32
		foundSchema         string
		dataBytes, idxBytes int64
		liveTup, deadTup    int64
	)
	err = tx.QueryRow(ctx, `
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
	`, resolvedSchema, tblName).Scan(&oid, &foundSchema, &dataBytes, &idxBytes, &liveTup, &deadTup)
	if err != nil {
		if err == pgx.ErrNoRows {
			return SingleTableCaptureResult{
				CapturedAt:   now,
				DatabaseName: resolvedSchema,
				TableName:    tblName,
			}, nil
		}
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return SingleTableCaptureResult{}, ErrTargetUnreachable
		}
		return SingleTableCaptureResult{}, err
	}

	sample := buildPGTableSizeSample(foundSchema, tblName, nonNegUint64(dataBytes), nonNegUint64(idxBytes), nonNegUint64(liveTup), nonNegUint64(deadTup), true)
	rawDDL, ddlErr := synthesizePGCreateTableTx(ctx, tx, oid, foundSchema, tblName)
	if ddlErr != nil && (ctx.Err() != nil || isPGTransportOrTimeoutError(ddlErr)) {
		return SingleTableCaptureResult{}, ErrTargetUnreachable
	}

	return SingleTableCaptureResult{
		CapturedAt:   now,
		DatabaseName: foundSchema,
		TableName:    tblName,
		SizeSample:   &sample,
		RawDDL:       rawDDL,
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
	`, healthMaxStatisticsRows)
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
		normIdxName := clampPGIdentLen(idxName)
		if isPrimary {
			normIdxName = "PRIMARY"
		}
		cols = append(cols, RawIndexColumn{
			DatabaseName: clampPGIdentLen(schemaName),
			TableName:    clampPGIdentLen(tblName),
			IndexName:    normIdxName,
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
	return FindRedundantIndexes(cols), makeCheckStatus("redundant_indexes", model.DBHealthCheckAvailable, ""), nil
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
			continue
		}
		ddl, ddlErr := synthesizePGCreateTableTx(ctx, sub, oid, s.DatabaseName, s.TableName)
		if ddlErr != nil {
			_ = sub.Rollback(context.Background())
			if ctx.Err() != nil || isPGTransportOrTimeoutError(ddlErr) {
				return nil, model.DBHealthCheckStatus{}, ddlErr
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
	return out, makeCheckStatus("schema_snapshot", model.DBHealthCheckAvailable, ""), nil
}

// synthesizePGCreateTableTx synthesizes a deterministic canonical PostgreSQL
// CREATE TABLE statement from pg_catalog using schemadiff.RenderCreateTable.
func synthesizePGCreateTableTx(ctx context.Context, tx pgx.Tx, relOID uint32, schemaName, tableName string) (string, error) {
	tblMeta := schemadiff.TableMeta{
		Name:    tableName,
		Columns: make([]schemadiff.ColumnMeta, 0, 16),
		Indexes: make([]schemadiff.IndexMeta, 0, 8),
	}

	var tblComment sql.NullString
	_ = tx.QueryRow(ctx, `SELECT pg_catalog.obj_description($1::oid, 'pg_class')`, relOID).Scan(&tblComment)
	if tblComment.Valid {
		tblMeta.TableComment = tblComment.String
	}

	colRows, err := tx.Query(ctx, `
		SELECT a.attnum::int,
		       a.attname::text,
		       pg_catalog.format_type(a.atttypid, a.atttypmod),
		       NOT a.attnotnull,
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

	attNames := make(map[int]string)
	for colRows.Next() {
		var (
			attnum                                      int
			colName, fmtType, defExpr, ident, gen, comm string
			nullable                                    bool
		)
		if scanErr := colRows.Scan(&attnum, &colName, &fmtType, &nullable, &defExpr, &ident, &gen, &comm); scanErr != nil {
			return "", scanErr
		}
		attNames[attnum] = colName
		col := schemadiff.ColumnMeta{
			Name:            colName,
			OrdinalPosition: attnum,
			DataType:        fmtType,
			ColumnType:      fmtType,
			Nullable:        nullable,
			Identity:        ident,
			Comment:         comm,
		}
		if gen != "" && defExpr != "" {
			col.GeneratedExpr = defExpr
			col.DefaultKind = schemadiff.DefaultNone
		} else if defExpr != "" {
			col.DefaultKind = schemadiff.DefaultExpression
			col.DefaultValue = defExpr
		} else {
			col.DefaultKind = schemadiff.DefaultNone
		}
		tblMeta.Columns = append(tblMeta.Columns, col)
	}
	if err := colRows.Err(); err != nil {
		return "", err
	}

	idxRows, err := tx.Query(ctx, `
		SELECT ic.relname::text,
		       i.indisprimary,
		       i.indisunique,
		       am.amname::text,
		       i.indnkeyatts::int,
		       i.indkey::int2[],
		       COALESCE(pg_catalog.pg_get_expr(i.indpred, i.indrelid), '')
		FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_catalog.pg_am am ON am.oid = ic.relam
		WHERE i.indrelid = $1::oid
		  AND i.indisvalid
		  AND i.indisready
		ORDER BY i.indisprimary DESC, ic.relname COLLATE "C" ASC
		LIMIT $2
	`, relOID, schemadiff.MaxIndexesPerTable)
	if err != nil {
		return "", err
	}
	defer idxRows.Close()

	for idxRows.Next() {
		var (
			idxName, amName, pred string
			isPrimary, isUnique   bool
			nKeyAtts              int
			indKey                []int16
		)
		if scanErr := idxRows.Scan(&idxName, &isPrimary, &isUnique, &amName, &nKeyAtts, &indKey, &pred); scanErr != nil {
			return "", scanErr
		}
		idx := schemadiff.IndexMeta{
			Name:        idxName,
			Primary:     isPrimary,
			Unique:      isUnique,
			IndexMethod: amName,
			Predicate:   pred,
			Valid:       true,
		}
		if nKeyAtts <= 0 || nKeyAtts > len(indKey) {
			nKeyAtts = len(indKey)
		}
		for pos := 0; pos < nKeyAtts; pos++ {
			att := int(indKey[pos])
			if name, ok := attNames[att]; ok && att > 0 {
				idx.Columns = append(idx.Columns, schemadiff.IndexColumnMeta{
					ColumnName:   name,
					OrdinalInKey: pos + 1,
				})
			} else {
				idx.Columns = append(idx.Columns, schemadiff.IndexColumnMeta{
					Expression:   "<expr>",
					OrdinalInKey: pos + 1,
				})
			}
		}
		for pos := nKeyAtts; pos < len(indKey); pos++ {
			att := int(indKey[pos])
			if name, ok := attNames[att]; ok && att > 0 {
				idx.IncludedColumns = append(idx.IncludedColumns, name)
			}
		}
		tblMeta.Indexes = append(tblMeta.Indexes, idx)
	}
	if err := idxRows.Err(); err != nil {
		return "", err
	}

	sort.Slice(tblMeta.Columns, func(i, j int) bool { return tblMeta.Columns[i].OrdinalPosition < tblMeta.Columns[j].OrdinalPosition })
	return schemadiff.RenderCreateTable(schemadiff.FamilyPostgreSQL, schemadiff.Endpoint{Schema: schemaName}, tblMeta), nil
}
