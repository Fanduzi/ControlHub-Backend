package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

const (
	maxTableWorkloadRows    = 100
	maxWorkloadDigestRows   = 200
	maxPersistedTableSample = 50
)

// TableWorkloadCollectResult holds one read-only cross-engine table workload
// sample with honest capability reporting (never fabricating zeros on denied or
// unavailable telemetry views).
type TableWorkloadCollectResult struct {
	Server           ServerInfo
	CapturedAt       time.Time
	CapabilityStatus string
	CapabilityReason string
	Samples          []model.DBTableWorkloadSample
}

// CollectTableWorkload dispatches a read-only cross-engine table workload and
// AST write-target attribution probe across MySQL/Percona/MariaDB, PostgreSQL
// 14-17, and TiDB v7.5+/v8.5+.
func (m *MultiEngineCollector) CollectTableWorkload(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (TableWorkloadCollectResult, error) {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEngineMySQL:
		return m.mysql.CollectTableWorkload(ctx, rawDSN, policy, pin)
	case model.DBDiagEnginePostgreSQL:
		return m.pg.CollectTableWorkload(ctx, rawDSN, policy, pin)
	case model.DBDiagEngineTiDB:
		return m.tidb.CollectTableWorkload(ctx, rawDSN, policy, pin)
	default:
		return TableWorkloadCollectResult{
			CapturedAt:       time.Now().UTC(),
			CapabilityStatus: model.DBWorkloadCapUnsupported,
			CapabilityReason: "Table workload attribution supports MySQL, TiDB, and PostgreSQL targets.",
		}, ErrUnsupportedEngine
	}
}

type rawTableIORow struct {
	DatabaseName string
	TableName    string
	InsertRows   uint64
	UpdateRows   uint64
	DeleteRows   uint64
	SelectRows   uint64
	TotalOps     uint64
	LatencyMs    float64
	RowsExamined uint64
}

type rawWorkloadDigestRow struct {
	SchemaName   string
	Digest       string
	DigestText   string
	StmtCount    uint64
	LatencyMs    float64
	RowsAffected uint64
	RowsExamined uint64
	RowsSent     uint64
}

// buildTableWorkloadSamples merges table-level I/O counters (when available)
// with AST-attributed statement digests, strictly crediting writes only to
// AST-verified write targets and keeping joined/source tables in
// ReadOnlyJoinedTables.
func buildTableWorkloadSamples(
	engine string,
	ioRows []rawTableIORow,
	digestRows []rawWorkloadDigestRow,
	defaultSchemaFallback string,
) []model.DBTableWorkloadSample {
	type acc struct {
		sample       model.DBTableWorkloadSample
		hasTableIO   bool
		hasDigestAST bool
		breakdown    model.DBWorkloadOpBreakdown
		digests      []model.DBWorkloadDigestItem
	}
	byKey := make(map[string]*acc, len(ioRows)+len(digestRows))
	getOrCreate := func(dbName, tblName string) *acc {
		dbName = sanitizeBoundedText(strings.TrimSpace(dbName), maxSanitizedFieldLength)
		tblName = sanitizeBoundedText(strings.TrimSpace(tblName), maxSanitizedFieldLength)
		key := strings.ToLower(model.FormatTableKey(dbName, tblName))
		if existing, ok := byKey[key]; ok {
			return existing
		}
		a := &acc{
			sample: model.DBTableWorkloadSample{
				DatabaseName: dbName,
				TableName:    tblName,
			},
		}
		byKey[key] = a
		return a
	}

	for _, ioRow := range ioRows {
		if strings.TrimSpace(ioRow.TableName) == "" || IsWorkloadSystemSchema(ioRow.DatabaseName) {
			continue
		}
		a := getOrCreate(ioRow.DatabaseName, ioRow.TableName)
		a.hasTableIO = true
		a.sample.CumInsertRows += ioRow.InsertRows
		a.sample.CumUpdateRows += ioRow.UpdateRows
		a.sample.CumDeleteRows += ioRow.DeleteRows
		a.sample.CumSelectRows += ioRow.SelectRows
		a.sample.CumLatencyMs = model.RoundTwoDecimals(a.sample.CumLatencyMs + ioRow.LatencyMs)
		a.sample.CumRowsExamined += ioRow.RowsExamined
	}

	for _, d := range digestRows {
		if strings.TrimSpace(d.Digest) == "" || strings.TrimSpace(d.DigestText) == "" {
			continue
		}
		defSchema := strings.TrimSpace(d.SchemaName)
		if defSchema == "" {
			defSchema = defaultSchemaFallback
		}
		attr := AnalyzeSQLWorkloadAST(engine, d.DigestText, defSchema)
		if !attr.Parsed || attr.OpType == "" {
			continue
		}
		safeText := SanitizeWorkloadDigestText(engine, d.DigestText)
		if safeText == "" {
			continue
		}

		readOnlyKeys := make([]string, 0, len(attr.ReadOnlyJoinedTables))
		for _, ro := range attr.ReadOnlyJoinedTables {
			readOnlyKeys = append(readOnlyKeys, ro.Key())
		}

		var targets []WorkloadTableRef
		isWriteOp := attr.OpType == model.DBWorkloadOpInsert ||
			attr.OpType == model.DBWorkloadOpUpdate ||
			attr.OpType == model.DBWorkloadOpDelete
		if isWriteOp {
			targets = attr.WriteTargets
		} else if attr.OpType == model.DBWorkloadOpSelect {
			targets = attr.ReadTables
		}
		if len(targets) == 0 {
			continue
		}

		nTargets := uint64(len(targets))
		splitStmt := d.StmtCount
		splitAffected := d.RowsAffected / nTargets
		splitExamined := d.RowsExamined / nTargets
		splitSent := d.RowsSent / nTargets
		splitLatency := model.RoundTwoDecimals(d.LatencyMs / float64(nTargets))

		for _, tgt := range targets {
			if IsWorkloadSystemSchema(tgt.DatabaseName) || strings.TrimSpace(tgt.TableName) == "" {
				continue
			}
			a := getOrCreate(tgt.DatabaseName, tgt.TableName)
			a.hasDigestAST = true
			a.sample.CumStmtCount += splitStmt
			if !a.hasTableIO {
				a.sample.CumLatencyMs = model.RoundTwoDecimals(a.sample.CumLatencyMs + splitLatency)
				a.sample.CumRowsExamined += splitExamined
				switch attr.OpType {
				case model.DBWorkloadOpInsert:
					a.sample.CumInsertRows += splitAffected
				case model.DBWorkloadOpUpdate:
					a.sample.CumUpdateRows += splitAffected
				case model.DBWorkloadOpDelete:
					a.sample.CumDeleteRows += splitAffected
				case model.DBWorkloadOpSelect:
					if splitSent > 0 {
						a.sample.CumSelectRows += splitSent
					} else {
						a.sample.CumSelectRows += splitExamined
					}
				}
			} else {
				// Hybrid enrichment: add digest rows_examined if table_io didn't report examined rows.
				if a.sample.CumRowsExamined == 0 && splitExamined > 0 {
					a.sample.CumRowsExamined += splitExamined
				}
			}

			var opRows uint64
			if isWriteOp {
				opRows = splitAffected
			} else if splitSent > 0 {
				opRows = splitSent
			} else {
				opRows = splitExamined
			}
			addOpBreakdown(&a.breakdown, attr.OpType, splitStmt, opRows, splitLatency, splitExamined)

			a.digests = append(a.digests, model.DBWorkloadDigestItem{
				Digest:               sanitizeBoundedText(d.Digest, 64),
				DigestText:           safeText,
				OpType:               attr.OpType,
				StmtCount:            splitStmt,
				RowsAffected:         opRows,
				TotalLatencyMs:       splitLatency,
				RowsExamined:         splitExamined,
				WriteTargetConfirmed: isWriteOp && attr.WriteTargetConfirmed,
				ReadOnlyJoinedTables: readOnlyKeys,
			})
		}
	}

	out := make([]model.DBTableWorkloadSample, 0, len(byKey))
	for _, a := range byKey {
		switch {
		case a.hasTableIO && a.hasDigestAST:
			a.sample.AttributionSource = model.DBWorkloadSourceHybrid
		case a.hasTableIO:
			a.sample.AttributionSource = model.DBWorkloadSourceTableIO
		default:
			a.sample.AttributionSource = model.DBWorkloadSourceDigestAST
		}
		if a.hasDigestAST {
			bd := a.breakdown
			a.sample.OpBreakdown = &bd
			a.sample.TopDigests = topWorkloadDigests(a.digests, model.MaxDBWorkloadDigestsTable)
		} else {
			a.sample.TopDigests = []model.DBWorkloadDigestItem{}
		}
		out = append(out, a.sample)
	}

	sort.Slice(out, func(i, j int) bool {
		wi := out[i].CumInsertRows + out[i].CumUpdateRows + out[i].CumDeleteRows
		wj := out[j].CumInsertRows + out[j].CumUpdateRows + out[j].CumDeleteRows
		if wi != wj {
			return wi > wj
		}
		ti := wi + out[i].CumSelectRows
		tj := wj + out[j].CumSelectRows
		if ti != tj {
			return ti > tj
		}
		if out[i].CumLatencyMs != out[j].CumLatencyMs {
			return out[i].CumLatencyMs > out[j].CumLatencyMs
		}
		return model.FormatTableKey(out[i].DatabaseName, out[i].TableName) < model.FormatTableKey(out[j].DatabaseName, out[j].TableName)
	})
	if len(out) > maxPersistedTableSample {
		out = out[:maxPersistedTableSample]
	}
	return out
}

func addOpBreakdown(bd *model.DBWorkloadOpBreakdown, op string, stmts, rows uint64, latencyMs float64, examined uint64) {
	var slot *model.DBWorkloadOpMetrics
	switch op {
	case model.DBWorkloadOpInsert:
		slot = &bd.Insert
	case model.DBWorkloadOpUpdate:
		slot = &bd.Update
	case model.DBWorkloadOpDelete:
		slot = &bd.Delete
	default:
		slot = &bd.Select
	}
	slot.StmtCount += stmts
	slot.RowsAffected += rows
	slot.LatencyMs = model.RoundTwoDecimals(slot.LatencyMs + latencyMs)
	slot.RowsExamined += examined
}

func topWorkloadDigests(items []model.DBWorkloadDigestItem, maxItems int) []model.DBWorkloadDigestItem {
	if len(items) == 0 {
		return []model.DBWorkloadDigestItem{}
	}
	// Merge duplicate digests on the same table first.
	byDigest := make(map[string]*model.DBWorkloadDigestItem, len(items))
	order := make([]string, 0, len(items))
	for _, it := range items {
		k := it.Digest + ":" + it.OpType
		if existing, ok := byDigest[k]; ok {
			existing.StmtCount += it.StmtCount
			existing.RowsAffected += it.RowsAffected
			existing.TotalLatencyMs = model.RoundTwoDecimals(existing.TotalLatencyMs + it.TotalLatencyMs)
			existing.RowsExamined += it.RowsExamined
			if it.WriteTargetConfirmed {
				existing.WriteTargetConfirmed = true
			}
			continue
		}
		cp := it
		if cp.ReadOnlyJoinedTables == nil {
			cp.ReadOnlyJoinedTables = []string{}
		}
		byDigest[k] = &cp
		order = append(order, k)
	}
	merged := make([]model.DBWorkloadDigestItem, 0, len(order))
	for _, k := range order {
		merged = append(merged, *byDigest[k])
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].RowsAffected != merged[j].RowsAffected {
			return merged[i].RowsAffected > merged[j].RowsAffected
		}
		if merged[i].TotalLatencyMs != merged[j].TotalLatencyMs {
			return merged[i].TotalLatencyMs > merged[j].TotalLatencyMs
		}
		if merged[i].StmtCount != merged[j].StmtCount {
			return merged[i].StmtCount > merged[j].StmtCount
		}
		return merged[i].Digest < merged[j].Digest
	})
	if len(merged) > maxItems {
		merged = merged[:maxItems]
	}
	return merged
}

// CollectTableWorkload opens a pinned read-only MySQL/Percona/MariaDB
// connection and collects table I/O waits + statement digests with AST
// write-target attribution.
func (c *MySQLCollector) CollectTableWorkload(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (TableWorkloadCollectResult, error) {
	now := c.now().UTC()
	db, err := c.openDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return TableWorkloadCollectResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return TableWorkloadCollectResult{}, ErrTargetUnreachable
	}
	if info.Flavor == model.DBDiagFlavorTiDB {
		return TableWorkloadCollectResult{}, ErrUnsupportedEngine
	}

	res, err := CollectMySQLTableWorkload(ctx, db, now)
	if err != nil || ctx.Err() != nil {
		return TableWorkloadCollectResult{}, ErrTargetUnreachable
	}
	res.Server = info
	return res, nil
}

// CollectMySQLTableWorkload gathers MySQL/Percona/MariaDB table workload from
// performance_schema.table_io_waits_summary_by_table and
// performance_schema.events_statements_summary_by_digest.
func CollectMySQLTableWorkload(ctx context.Context, db *sql.DB, now time.Time) (TableWorkloadCollectResult, error) {
	out := TableWorkloadCollectResult{
		CapturedAt:       now.UTC(),
		CapabilityStatus: model.DBWorkloadCapUnavailable,
		Samples:          []model.DBTableWorkloadSample{},
	}

	psEnabled, psErr := isPerformanceSchemaEnabled(ctx, db)
	if psErr != nil {
		return out, psErr
	}
	if !psEnabled {
		out.CapabilityStatus = model.DBWorkloadCapUnavailable
		out.CapabilityReason = "performance_schema is disabled on this MySQL instance."
		return out, nil
	}

	ioRows, ioCap, ioErr := queryMySQLTableIOWaits(ctx, db)
	if ioErr != nil {
		return out, ioErr
	}
	digestRows, digCap, digErr := queryMySQLWorkloadDigests(ctx, db)
	if digErr != nil {
		return out, digErr
	}

	switch {
	case ioCap == model.DBWorkloadCapAvailable && digCap == model.DBWorkloadCapAvailable:
		out.CapabilityStatus = model.DBWorkloadCapAvailable
	case ioCap == model.DBWorkloadCapAvailable:
		out.CapabilityStatus = model.DBWorkloadCapPartial
		out.CapabilityReason = "Table I/O counters are available, but events_statements_summary_by_digest is " + digCap + "."
	case digCap == model.DBWorkloadCapAvailable:
		out.CapabilityStatus = model.DBWorkloadCapPartial
		out.CapabilityReason = "Statement digest attribution is available, but table_io_waits_summary_by_table is " + ioCap + "."
	case ioCap == model.DBWorkloadCapPermissionDenied || digCap == model.DBWorkloadCapPermissionDenied:
		out.CapabilityStatus = model.DBWorkloadCapPermissionDenied
		out.CapabilityReason = "Diagnostic credential lacks SELECT privilege on performance_schema table I/O and statement digest summaries."
		return out, nil
	default:
		out.CapabilityStatus = model.DBWorkloadCapUnavailable
		out.CapabilityReason = "performance_schema table I/O and statement digest summaries are unavailable on this instance."
		return out, nil
	}

	out.Samples = buildTableWorkloadSamples(model.DBDiagEngineMySQL, ioRows, digestRows, "")
	return out, nil
}

func queryMySQLTableIOWaits(ctx context.Context, db *sql.DB) ([]rawTableIORow, string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(OBJECT_SCHEMA, ''),
		       COALESCE(OBJECT_NAME, ''),
		       COALESCE(COUNT_INSERT, 0),
		       COALESCE(COUNT_UPDATE, 0),
		       COALESCE(COUNT_DELETE, 0),
		       COALESCE(COUNT_FETCH, 0),
		       COALESCE(COUNT_STAR, 0),
		       COALESCE(SUM_TIMER_WAIT, 0)
		FROM performance_schema.table_io_waits_summary_by_table
		WHERE OBJECT_TYPE = 'TABLE'
		  AND OBJECT_SCHEMA IS NOT NULL
		  AND OBJECT_SCHEMA <> ''
		  AND LOWER(OBJECT_SCHEMA) NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		  AND COUNT_STAR > 0
		ORDER BY (COALESCE(COUNT_INSERT, 0) + COALESCE(COUNT_UPDATE, 0) + COALESCE(COUNT_DELETE, 0)) DESC,
		         COUNT_STAR DESC
		LIMIT ?
	`, maxTableWorkloadRows)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBWorkloadCapUnavailable, err
		}
		if isMySQLAccessDenied(err) {
			return nil, model.DBWorkloadCapPermissionDenied, nil
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			return nil, model.DBWorkloadCapUnsupported, nil
		}
		return nil, model.DBWorkloadCapUnavailable, nil
	}
	defer rows.Close()

	out := make([]rawTableIORow, 0, maxTableWorkloadRows)
	for rows.Next() {
		var (
			schemaName, tableName                           string
			ins, upd, del, fetch, totalOps, sumTimerWaitPic uint64
		)
		if scanErr := rows.Scan(&schemaName, &tableName, &ins, &upd, &del, &fetch, &totalOps, &sumTimerWaitPic); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBWorkloadCapUnavailable, scanErr
			}
			return nil, model.DBWorkloadCapUnavailable, nil
		}
		out = append(out, rawTableIORow{
			DatabaseName: schemaName,
			TableName:    tableName,
			InsertRows:   ins,
			UpdateRows:   upd,
			DeleteRows:   del,
			SelectRows:   fetch,
			TotalOps:     totalOps,
			LatencyMs:    picoToMs(sumTimerWaitPic),
		})
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBWorkloadCapUnavailable, err
		}
		return nil, model.DBWorkloadCapUnavailable, nil
	}
	return out, model.DBWorkloadCapAvailable, nil
}

func queryMySQLWorkloadDigests(ctx context.Context, db *sql.DB) ([]rawWorkloadDigestRow, string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(SCHEMA_NAME, ''),
		       COALESCE(DIGEST, ''),
		       DIGEST_TEXT,
		       COALESCE(COUNT_STAR, 0),
		       COALESCE(SUM_TIMER_WAIT, 0),
		       COALESCE(SUM_ROWS_AFFECTED, 0),
		       COALESCE(SUM_ROWS_EXAMINED, 0),
		       COALESCE(SUM_ROWS_SENT, 0)
		FROM performance_schema.events_statements_summary_by_digest
		WHERE DIGEST IS NOT NULL AND DIGEST <> ''
		  AND DIGEST_TEXT IS NOT NULL AND DIGEST_TEXT <> ''
		  AND COALESCE(LOWER(SCHEMA_NAME), '') NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')
		ORDER BY (COALESCE(SUM_ROWS_AFFECTED, 0) + COALESCE(SUM_ROWS_EXAMINED, 0)) DESC,
		         SUM_TIMER_WAIT DESC
		LIMIT ?
	`, maxWorkloadDigestRows)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBWorkloadCapUnavailable, err
		}
		if isMySQLAccessDenied(err) {
			return nil, model.DBWorkloadCapPermissionDenied, nil
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			return nil, model.DBWorkloadCapUnsupported, nil
		}
		return nil, model.DBWorkloadCapUnavailable, nil
	}
	defer rows.Close()

	out := make([]rawWorkloadDigestRow, 0, maxWorkloadDigestRows)
	for rows.Next() {
		var (
			schemaName, digest                           string
			digestText                                   sql.NullString
			countStar, sumPico, affected, examined, sent uint64
		)
		if scanErr := rows.Scan(&schemaName, &digest, &digestText, &countStar, &sumPico, &affected, &examined, &sent); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return nil, model.DBWorkloadCapUnavailable, scanErr
			}
			return nil, model.DBWorkloadCapUnavailable, nil
		}
		if !digestText.Valid || strings.TrimSpace(digestText.String) == "" {
			continue
		}
		out = append(out, rawWorkloadDigestRow{
			SchemaName:   schemaName,
			Digest:       digest,
			DigestText:   digestText.String,
			StmtCount:    countStar,
			LatencyMs:    picoToMs(sumPico),
			RowsAffected: affected,
			RowsExamined: examined,
			RowsSent:     sent,
		})
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return nil, model.DBWorkloadCapUnavailable, err
		}
		return nil, model.DBWorkloadCapUnavailable, nil
	}
	return out, model.DBWorkloadCapAvailable, nil
}

// CollectTableWorkload opens a pinned read-only PostgreSQL 14-17 connection
// and gathers pg_stat_user_tables + optional pg_stat_statements AST attribution.
func (c *PGCollector) CollectTableWorkload(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (TableWorkloadCollectResult, error) {
	now := c.now().UTC()
	conn, err := c.openConn(ctx, rawDSN, policy, &pin, true)
	if err != nil {
		return TableWorkloadCollectResult{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	info, err := DetectPGServerInfo(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return TableWorkloadCollectResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction {
		privs, pErr := InspectPGPrivileges(ctx, conn)
		if pErr != nil || ctx.Err() != nil {
			return TableWorkloadCollectResult{}, ErrTargetUnreachable
		}
		assessment := EvaluatePGPrivilegeAssessment(privs, model.DBDiagCredKindDiagnosticRO)
		if assessment.Overprivileged || assessment.Indeterminate {
			return TableWorkloadCollectResult{}, ErrCredentialOverprivileged
		}
	}

	res, err := CollectPGTableWorkload(ctx, conn, now)
	if err != nil || ctx.Err() != nil {
		return TableWorkloadCollectResult{}, ErrTargetUnreachable
	}
	res.Server = info
	return res, nil
}

// CollectPGTableWorkload collects PostgreSQL table workload from
// pg_stat_user_tables and optional pg_stat_statements.
func CollectPGTableWorkload(ctx context.Context, conn *pgx.Conn, now time.Time) (TableWorkloadCollectResult, error) {
	out := TableWorkloadCollectResult{
		CapturedAt:       now.UTC(),
		CapabilityStatus: model.DBWorkloadCapUnavailable,
		Samples:          []model.DBTableWorkloadSample{},
	}

	ioRows, ioCap, ioErr := queryPGTableStatIO(ctx, conn)
	if ioErr != nil {
		return out, ioErr
	}
	digestRows, digCap, digErr := queryPGWorkloadDigests(ctx, conn)
	if digErr != nil {
		return out, digErr
	}

	switch {
	case ioCap == model.DBWorkloadCapAvailable && digCap == model.DBWorkloadCapAvailable:
		out.CapabilityStatus = model.DBWorkloadCapAvailable
	case ioCap == model.DBWorkloadCapAvailable:
		out.CapabilityStatus = model.DBWorkloadCapPartial
		out.CapabilityReason = "pg_stat_user_tables counters are available; pg_stat_statements digest attribution is " + digCap + "."
	case ioCap == model.DBWorkloadCapPermissionDenied:
		out.CapabilityStatus = model.DBWorkloadCapPermissionDenied
		out.CapabilityReason = "Diagnostic role lacks permission to read pg_stat_user_tables."
		return out, nil
	default:
		out.CapabilityStatus = model.DBWorkloadCapUnavailable
		out.CapabilityReason = "pg_stat_user_tables is unavailable on this PostgreSQL target."
		return out, nil
	}

	out.Samples = buildTableWorkloadSamples(model.DBDiagEnginePostgreSQL, ioRows, digestRows, "public")
	return out, nil
}

func queryPGTableStatIO(ctx context.Context, conn *pgx.Conn) ([]rawTableIORow, string, error) {
	rows, err := conn.Query(ctx, `
		SELECT COALESCE(schemaname, ''),
		       COALESCE(relname, ''),
		       COALESCE(n_tup_ins, 0)::bigint,
		       COALESCE(n_tup_upd, 0)::bigint,
		       COALESCE(n_tup_del, 0)::bigint,
		       (COALESCE(seq_tup_read, 0) + COALESCE(idx_tup_fetch, 0))::bigint,
		       (COALESCE(seq_scan, 0) + COALESCE(idx_scan, 0))::bigint
		FROM pg_catalog.pg_stat_user_tables
		WHERE schemaname NOT IN ('pg_catalog', 'information_schema')
		  AND schemaname NOT LIKE 'pg_toast%'
		  AND schemaname NOT LIKE 'pg_temp%'
		  AND (COALESCE(n_tup_ins, 0) + COALESCE(n_tup_upd, 0) + COALESCE(n_tup_del, 0) + COALESCE(seq_tup_read, 0) + COALESCE(idx_tup_fetch, 0)) > 0
		ORDER BY (COALESCE(n_tup_ins, 0) + COALESCE(n_tup_upd, 0) + COALESCE(n_tup_del, 0)) DESC,
		         (COALESCE(seq_tup_read, 0) + COALESCE(idx_tup_fetch, 0)) DESC
		LIMIT $1
	`, maxTableWorkloadRows)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return nil, model.DBWorkloadCapUnavailable, err
		}
		if isPGPermissionDenied(err) {
			return nil, model.DBWorkloadCapPermissionDenied, nil
		}
		if isPGUndefinedObject(err) {
			return nil, model.DBWorkloadCapUnsupported, nil
		}
		return nil, model.DBWorkloadCapUnavailable, nil
	}
	defer rows.Close()

	out := make([]rawTableIORow, 0, maxTableWorkloadRows)
	for rows.Next() {
		var (
			schemaName, tableName             string
			ins, upd, del, tupRead, scanCount int64
		)
		if scanErr := rows.Scan(&schemaName, &tableName, &ins, &upd, &del, &tupRead, &scanCount); scanErr != nil {
			return nil, model.DBWorkloadCapUnavailable, scanErr
		}
		out = append(out, rawTableIORow{
			DatabaseName: schemaName,
			TableName:    tableName,
			InsertRows:   clampNonNegInt64(ins),
			UpdateRows:   clampNonNegInt64(upd),
			DeleteRows:   clampNonNegInt64(del),
			SelectRows:   clampNonNegInt64(tupRead),
			TotalOps:     clampNonNegInt64(scanCount),
			RowsExamined: clampNonNegInt64(tupRead),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, model.DBWorkloadCapUnavailable, err
	}
	return out, model.DBWorkloadCapAvailable, nil
}

func queryPGWorkloadDigests(ctx context.Context, conn *pgx.Conn) ([]rawWorkloadDigestRow, string, error) {
	capStatus, _, err := probePGStatStatementsCapability(ctx, conn)
	if err != nil {
		return nil, model.DBWorkloadCapUnavailable, err
	}
	if capStatus != model.DBDiagCapAvailable {
		switch capStatus {
		case model.DBDiagCapDenied:
			return nil, model.DBWorkloadCapPermissionDenied, nil
		case model.DBDiagCapUnsupported:
			return nil, model.DBWorkloadCapUnsupported, nil
		default:
			return nil, model.DBWorkloadCapUnavailable, nil
		}
	}
	extSchema, found, err := lookupPGStatStatementsSchema(ctx, conn)
	if err != nil {
		return nil, model.DBWorkloadCapUnavailable, err
	}
	if !found {
		return nil, model.DBWorkloadCapUnsupported, nil
	}
	ident := pgx.Identifier{extSchema, "pg_stat_statements"}.Sanitize()

	rows, qErr := conn.Query(ctx, fmt.Sprintf(`
		SELECT COALESCE(s.queryid::text, '') AS qid,
		       COALESCE(s.query, '') AS query_text,
		       COALESCE(SUM(s.calls), 0)::bigint,
		       COALESCE(SUM(s.total_exec_time), 0),
		       COALESCE(SUM(s.rows), 0)::bigint
		FROM %s s
		WHERE s.queryid IS NOT NULL
		  AND s.dbid = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
		  AND s.query IS NOT NULL
		  AND s.query <> ''
		  AND s.query <> '<insufficient privilege>'
		GROUP BY COALESCE(s.queryid::text, ''), COALESCE(s.query, '')
		ORDER BY SUM(COALESCE(s.rows, 0)) DESC, SUM(COALESCE(s.total_exec_time, 0)) DESC
		LIMIT $1
	`, ident), maxWorkloadDigestRows)
	if qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return nil, model.DBWorkloadCapUnavailable, qErr
		}
		if isPGPermissionDenied(qErr) {
			return nil, model.DBWorkloadCapPermissionDenied, nil
		}
		if isPGPrerequisiteState(qErr) || isPGUndefinedObject(qErr) {
			return nil, model.DBWorkloadCapUnavailable, nil
		}
		return nil, model.DBWorkloadCapUnavailable, nil
	}
	defer rows.Close()

	out := make([]rawWorkloadDigestRow, 0, maxWorkloadDigestRows)
	for rows.Next() {
		var (
			qid, queryText string
			calls, rowCnt  int64
			totalMs        float64
		)
		if scanErr := rows.Scan(&qid, &queryText, &calls, &totalMs, &rowCnt); scanErr != nil {
			return nil, model.DBWorkloadCapUnavailable, scanErr
		}
		trimmed := strings.TrimSpace(queryText)
		if trimmed == "" || strings.EqualFold(trimmed, "<insufficient privilege>") {
			continue
		}
		out = append(out, rawWorkloadDigestRow{
			SchemaName:   "public",
			Digest:       qid,
			DigestText:   trimmed,
			StmtCount:    clampNonNegInt64(calls),
			LatencyMs:    model.RoundTwoDecimals(totalMs),
			RowsAffected: clampNonNegInt64(rowCnt),
			RowsExamined: clampNonNegInt64(rowCnt),
			RowsSent:     clampNonNegInt64(rowCnt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, model.DBWorkloadCapUnavailable, err
	}
	return out, model.DBWorkloadCapAvailable, nil
}

func clampNonNegInt64(v int64) uint64 {
	if v <= 0 {
		return 0
	}
	return uint64(v)
}

// CollectTableWorkload opens a pinned read-only TiDB connection and gathers
// CLUSTER_STATEMENTS_SUMMARY (fallback STATEMENTS_SUMMARY) with strict AST
// write-target attribution (never blindly attributing writes to read-only joined tables).
func (c *TiDBCollector) CollectTableWorkload(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
) (TableWorkloadCollectResult, error) {
	now := c.now().UTC()
	db, err := c.openDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return TableWorkloadCollectResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return TableWorkloadCollectResult{}, ErrTargetUnreachable
	}
	if info.Flavor != model.DBDiagFlavorTiDB {
		return TableWorkloadCollectResult{}, ErrUnsupportedEngine
	}

	res, err := CollectTiDBTableWorkload(ctx, db, now)
	if err != nil || ctx.Err() != nil {
		return TableWorkloadCollectResult{}, ErrTargetUnreachable
	}
	res.Server = info
	return res, nil
}

// CollectTiDBTableWorkload collects TiDB table workload from
// INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY (falling back to
// INFORMATION_SCHEMA.STATEMENTS_SUMMARY) and attributes writes strictly via AST.
func CollectTiDBTableWorkload(ctx context.Context, db *sql.DB, now time.Time) (TableWorkloadCollectResult, error) {
	out := TableWorkloadCollectResult{
		CapturedAt:       now.UTC(),
		CapabilityStatus: model.DBWorkloadCapUnavailable,
		Samples:          []model.DBTableWorkloadSample{},
	}

	rows, err := queryTiDBWorkloadDigests(ctx, db, "INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY")
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			rows, err = queryTiDBWorkloadDigests(ctx, db, "INFORMATION_SCHEMA.STATEMENTS_SUMMARY")
			if err != nil {
				if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
					return out, err
				}
				if isMySQLAccessDenied(err) {
					out.CapabilityStatus = model.DBWorkloadCapPermissionDenied
					out.CapabilityReason = "Diagnostic credential lacks privilege to read TiDB STATEMENTS_SUMMARY."
					return out, nil
				}
				out.CapabilityStatus = model.DBWorkloadCapUnavailable
				out.CapabilityReason = "TiDB STATEMENTS_SUMMARY is unavailable on this cluster."
				return out, nil
			}
		} else if isMySQLAccessDenied(err) {
			out.CapabilityStatus = model.DBWorkloadCapPermissionDenied
			out.CapabilityReason = "Diagnostic credential lacks privilege to read TiDB CLUSTER_STATEMENTS_SUMMARY."
			return out, nil
		} else {
			out.CapabilityStatus = model.DBWorkloadCapUnavailable
			out.CapabilityReason = "TiDB CLUSTER_STATEMENTS_SUMMARY is unavailable on this cluster."
			return out, nil
		}
	}

	out.CapabilityStatus = model.DBWorkloadCapAvailable
	out.Samples = buildTableWorkloadSamples(model.DBDiagEngineTiDB, nil, rows, "")
	return out, nil
}

func queryTiDBWorkloadDigests(ctx context.Context, db *sql.DB, tableName string) ([]rawWorkloadDigestRow, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT COALESCE(SCHEMA_NAME, '') AS schema_key,
		       COALESCE(DIGEST, '') AS digest_key,
		       MAX(DIGEST_TEXT) AS sample_digest_text,
		       COALESCE(SUM(COALESCE(EXEC_COUNT, 0)), 0) AS sum_exec,
		       COALESCE(SUM(COALESCE(SUM_LATENCY, 0)), 0) AS sum_lat,
		       COALESCE(SUM(COALESCE(AVG_AFFECTED_ROWS, 0) * COALESCE(EXEC_COUNT, 0)), 0) AS sum_affected,
		       COALESCE(SUM(COALESCE(AVG_PROCESSED_KEYS, 0) * COALESCE(EXEC_COUNT, 0)), 0) AS sum_proc_keys
		FROM %s
		WHERE DIGEST IS NOT NULL AND DIGEST <> ''
		  AND DIGEST_TEXT IS NOT NULL AND DIGEST_TEXT <> ''
		  AND COALESCE(LOWER(SCHEMA_NAME), '') NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys', 'metrics_schema')
		GROUP BY COALESCE(SCHEMA_NAME, ''), COALESCE(DIGEST, '')
		ORDER BY sum_affected DESC, sum_lat DESC
		LIMIT ?
	`, tableName), maxWorkloadDigestRows)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]rawWorkloadDigestRow, 0, maxWorkloadDigestRows)
	for rows.Next() {
		var (
			schemaName, digest string
			digestText         sql.NullString
			execCount, sumNs   uint64
			sumAff, sumKeys    float64
		)
		if scanErr := rows.Scan(&schemaName, &digest, &digestText, &execCount, &sumNs, &sumAff, &sumKeys); scanErr != nil {
			return nil, scanErr
		}
		if !digestText.Valid || strings.TrimSpace(digestText.String) == "" {
			continue
		}
		var affected, examined uint64
		if sumAff > 0 {
			affected = uint64(math.Round(sumAff))
		}
		if sumKeys > 0 {
			examined = uint64(math.Round(sumKeys))
		}
		out = append(out, rawWorkloadDigestRow{
			SchemaName:   schemaName,
			Digest:       digest,
			DigestText:   digestText.String,
			StmtCount:    execCount,
			LatencyMs:    nanoToMs(sumNs),
			RowsAffected: affected,
			RowsExamined: examined,
			RowsSent:     affected,
		})
	}
	return out, rows.Err()
}
