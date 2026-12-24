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
	maxTableWorkloadRows        = 100
	maxWorkloadDigestRows       = 200
	maxPersistedTableSample     = 50
	maxCollectedDigestsPerTable = 20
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
	DatabaseName    string
	TableName       string
	InsertRows      uint64
	UpdateRows      uint64
	DeleteRows      uint64
	SelectRows      uint64
	TotalOps        uint64
	LatencyMs       float64
	RowsExamined    uint64
	HasLatency      bool
	HasRowsExamined bool
}

type rawWorkloadDigestRow struct {
	SchemaName    string
	Digest        string
	DigestText    string
	StmtCount     uint64
	LatencyMs     float64
	RowsAffected  uint64
	RowsExamined  uint64
	RowsSent      uint64
	IntervalEpoch string
}

// buildTableWorkloadSamples merges table-level I/O counters (when available)
// with AST-attributed statement digests, strictly crediting writes only to
// AST-verified write targets and keeping joined/source tables in
// ReadOnlyJoinedTables. Source metrics are accumulated separately and combined
// once per metric so hybrid PostgreSQL latency and multi-digest MySQL examined
// rows are never lost.
func buildTableWorkloadSamples(
	engine string,
	ioRows []rawTableIORow,
	digestRows []rawWorkloadDigestRow,
	defaultSchemaFallback string,
) []model.DBTableWorkloadSample {
	type acc struct {
		dbName, tblName string
		hasTableIO      bool
		hasDigestAST    bool

		// Table I/O source totals
		ioInsertRows   uint64
		ioUpdateRows   uint64
		ioDeleteRows   uint64
		ioSelectRows   uint64
		ioLatencyMs    float64
		ioRowsExamined uint64
		ioHasLatency   bool
		ioHasExamined  bool

		// Digest AST source totals
		digInsertRows   uint64
		digUpdateRows   uint64
		digDeleteRows   uint64
		digSelectRows   uint64
		digStmtCount    uint64
		digLatencyMs    float64
		digRowsExamined uint64

		intervalEpoch string
		breakdown     model.DBWorkloadOpBreakdown
		digests       []model.DBWorkloadDigestItem
	}
	byKey := make(map[string]*acc, len(ioRows)+len(digestRows))
	getOrCreate := func(dbName, tblName string) *acc {
		dbName = sanitizeBoundedText(strings.TrimSpace(dbName), maxSanitizedFieldLength)
		tblName = sanitizeBoundedText(strings.TrimSpace(tblName), maxSanitizedFieldLength)
		// Preserve physical identifier case matching utf8mb4_0900_bin storage.
		key := model.FormatTableKey(dbName, tblName)
		if existing, ok := byKey[key]; ok {
			return existing
		}
		a := &acc{
			dbName:  dbName,
			tblName: tblName,
		}
		byKey[key] = a
		return a
	}

	for _, ioRow := range ioRows {
		if strings.TrimSpace(ioRow.TableName) == "" || IsWorkloadSystemSchemaForEngine(engine, ioRow.DatabaseName) {
			continue
		}
		a := getOrCreate(ioRow.DatabaseName, ioRow.TableName)
		a.hasTableIO = true
		a.ioInsertRows += ioRow.InsertRows
		a.ioUpdateRows += ioRow.UpdateRows
		a.ioDeleteRows += ioRow.DeleteRows
		a.ioSelectRows += ioRow.SelectRows
		a.ioLatencyMs = model.RoundTwoDecimals(a.ioLatencyMs + ioRow.LatencyMs)
		a.ioRowsExamined += ioRow.RowsExamined
		if ioRow.HasLatency || ioRow.LatencyMs > 0 {
			a.ioHasLatency = true
		}
		if ioRow.HasRowsExamined || ioRow.RowsExamined > 0 {
			a.ioHasExamined = true
		}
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
		epoch := strings.TrimSpace(d.IntervalEpoch)

		for _, tgt := range targets {
			if IsWorkloadSystemSchemaForEngine(engine, tgt.DatabaseName) || strings.TrimSpace(tgt.TableName) == "" {
				continue
			}
			a := getOrCreate(tgt.DatabaseName, tgt.TableName)
			a.hasDigestAST = true
			a.digStmtCount += splitStmt
			a.digLatencyMs = model.RoundTwoDecimals(a.digLatencyMs + splitLatency)
			a.digRowsExamined += splitExamined
			switch attr.OpType {
			case model.DBWorkloadOpInsert:
				a.digInsertRows += splitAffected
			case model.DBWorkloadOpUpdate:
				a.digUpdateRows += splitAffected
			case model.DBWorkloadOpDelete:
				a.digDeleteRows += splitAffected
			case model.DBWorkloadOpSelect:
				if splitSent > 0 {
					a.digSelectRows += splitSent
				} else {
					a.digSelectRows += splitExamined
				}
			}
			if epoch != "" {
				if strings.HasPrefix(epoch, "mixed") {
					a.intervalEpoch = "mixed"
				} else if a.intervalEpoch == "" {
					a.intervalEpoch = epoch
				} else if a.intervalEpoch != epoch {
					a.intervalEpoch = "mixed"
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
		sample := model.DBTableWorkloadSample{
			DatabaseName:        a.dbName,
			TableName:           a.tblName,
			SourceIntervalEpoch: a.intervalEpoch,
		}
		if a.hasTableIO {
			sample.CumInsertRows = a.ioInsertRows
			sample.CumUpdateRows = a.ioUpdateRows
			sample.CumDeleteRows = a.ioDeleteRows
			sample.CumSelectRows = a.ioSelectRows
		} else {
			sample.CumInsertRows = a.digInsertRows
			sample.CumUpdateRows = a.digUpdateRows
			sample.CumDeleteRows = a.digDeleteRows
			sample.CumSelectRows = a.digSelectRows
		}
		// Statement execution counts always come from digest telemetry.
		sample.CumStmtCount = a.digStmtCount
		// Latency: prefer table I/O when that source reports latency (MySQL);
		// otherwise carry summed digest latency (PostgreSQL hybrid, TiDB).
		if a.hasTableIO && a.ioHasLatency {
			sample.CumLatencyMs = a.ioLatencyMs
		} else {
			sample.CumLatencyMs = a.digLatencyMs
		}
		// Rows examined: prefer table I/O when that source reports examined/read
		// tuples (PostgreSQL); otherwise carry summed digest rows_examined
		// across ALL matching digests (MySQL hybrid, TiDB).
		if a.hasTableIO && a.ioHasExamined {
			sample.CumRowsExamined = a.ioRowsExamined
		} else {
			sample.CumRowsExamined = a.digRowsExamined
		}

		switch {
		case a.hasTableIO && a.hasDigestAST:
			sample.AttributionSource = model.DBWorkloadSourceHybrid
		case a.hasTableIO:
			sample.AttributionSource = model.DBWorkloadSourceTableIO
		default:
			sample.AttributionSource = model.DBWorkloadSourceDigestAST
		}
		if a.hasDigestAST {
			bd := a.breakdown
			sample.OpBreakdown = &bd
			sample.TopDigests = topWorkloadDigests(a.digests, maxCollectedDigestsPerTable)
		} else {
			sample.TopDigests = []model.DBWorkloadDigestItem{}
		}
		out = append(out, sample)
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
			DatabaseName:    schemaName,
			TableName:       tableName,
			InsertRows:      ins,
			UpdateRows:      upd,
			DeleteRows:      del,
			SelectRows:      fetch,
			TotalOps:        totalOps,
			LatencyMs:       picoToMs(sumTimerWaitPic),
			HasLatency:      true,
			HasRowsExamined: false,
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

	// Leave default schema empty for PostgreSQL digests so unqualified SQL
	// never fabricates "public.<table>" when search_path targets another schema.
	out.Samples = buildTableWorkloadSamples(model.DBDiagEnginePostgreSQL, ioRows, digestRows, "")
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
			DatabaseName:    schemaName,
			TableName:       tableName,
			InsertRows:      clampNonNegInt64(ins),
			UpdateRows:      clampNonNegInt64(upd),
			DeleteRows:      clampNonNegInt64(del),
			SelectRows:      clampNonNegInt64(tupRead),
			TotalOps:        clampNonNegInt64(scanCount),
			RowsExamined:    clampNonNegInt64(tupRead),
			HasLatency:      false,
			HasRowsExamined: true,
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
			SchemaName:   "",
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
		       COALESCE(SUM(COALESCE(AVG_PROCESSED_KEYS, 0) * COALESCE(EXEC_COUNT, 0)), 0) AS sum_proc_keys,
		       COALESCE(DATE_FORMAT(MIN(SUMMARY_BEGIN_TIME), '%%Y-%%m-%%dT%%H:%%i:%%sZ'), '') AS min_begin_time,
		       COALESCE(DATE_FORMAT(MAX(SUMMARY_BEGIN_TIME), '%%Y-%%m-%%dT%%H:%%i:%%sZ'), '') AS max_begin_time,
		       COUNT(DISTINCT SUMMARY_BEGIN_TIME) AS epoch_count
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
			minBegin, maxBegin string
			epochCount         uint64
		)
		if scanErr := rows.Scan(&schemaName, &digest, &digestText, &execCount, &sumNs, &sumAff, &sumKeys, &minBegin, &maxBegin, &epochCount); scanErr != nil {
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
		epoch := strings.TrimSpace(minBegin)
		if epochCount > 1 || (minBegin != "" && maxBegin != "" && minBegin != maxBegin) {
			epoch = "mixed:" + strings.TrimSpace(minBegin) + ":" + strings.TrimSpace(maxBegin)
		}
		out = append(out, rawWorkloadDigestRow{
			SchemaName:    schemaName,
			Digest:        digest,
			DigestText:    digestText.String,
			StmtCount:     execCount,
			LatencyMs:     nanoToMs(sumNs),
			RowsAffected:  affected,
			RowsExamined:  examined,
			RowsSent:      affected,
			IntervalEpoch: epoch,
		})
	}
	return out, rows.Err()
}
