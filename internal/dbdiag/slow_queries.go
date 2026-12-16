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
	defaultSlowQueryLimit = 20
	maxSlowQueryLimit     = 50
)

// SlowQueryCollectOptions controls bounded Top SQL collection.
type SlowQueryCollectOptions struct {
	SortBy        string
	SchemaFilter  string
	Limit         int
	IncludeSystem bool
}

// SlowQueryCollectResult captures live Top SQL digests from one read-only probe.
type SlowQueryCollectResult struct {
	Server      ServerInfo
	CapturedAt  time.Time
	SlowDigests model.DBDiagSlowDigestsSummary
}

func normalizeSlowQueryCollectOpts(opts SlowQueryCollectOptions) SlowQueryCollectOptions {
	sortBy, err := model.NormalizeDBSlowQuerySortBy(opts.SortBy)
	if err != nil {
		sortBy = model.DBSlowQuerySortTotalLatency
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultSlowQueryLimit
	}
	if limit > maxSlowQueryLimit {
		limit = maxSlowQueryLimit
	}
	return SlowQueryCollectOptions{
		SortBy:        sortBy,
		SchemaFilter:  strings.TrimSpace(opts.SchemaFilter),
		Limit:         limit,
		IncludeSystem: opts.IncludeSystem,
	}
}

// IsSystemOrNoiseSlowDigest reports whether a slow-query digest belongs to a
// MySQL/TiDB internal system schema or is a non-business admin/DDL/transaction/
// system-probe statement that should be filtered out when includeSystem=false.
func IsSystemOrNoiseSlowDigest(schemaName string, digestText *string) bool {
	switch strings.ToLower(strings.TrimSpace(schemaName)) {
	case "performance_schema", "information_schema", "mysql", "sys":
		return true
	}
	if digestText == nil {
		return false
	}
	trimmed := strings.TrimSpace(*digestText)
	if trimmed == "" {
		return false
	}
	upper := strings.ToUpper(trimmed)
	switch upper {
	case "BEGIN", "COMMIT", "ROLLBACK", "START TRANSACTION":
		return true
	}
	for _, prefix := range []string{
		"SHOW ",
		"SET ",
		"USE ",
		"BEGIN ",
		"COMMIT ",
		"ROLLBACK ",
		"START TRANSACTION ",
		"CREATE ",
		"DROP ",
		"ALTER ",
		"TRUNCATE ",
		"GRANT ",
		"REVOKE ",
		"FLUSH ",
		"SELECT @@",
	} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, "performance_schema") || strings.Contains(lower, "information_schema")
}

// mysqlSlowDigestNoiseFilterSQL returns the SQL WHERE clause fragment excluding
// system schemas and non-business admin/DDL/probe digests on MySQL and TiDB.
func mysqlSlowDigestNoiseFilterSQL() string {
	return `
		AND COALESCE(LOWER(SCHEMA_NAME), '') NOT IN ('performance_schema', 'information_schema', 'mysql', 'sys')
		AND (
			DIGEST_TEXT IS NULL OR (
				UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'SHOW %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'SET %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'USE %'
				AND UPPER(LTRIM(DIGEST_TEXT)) <> 'BEGIN'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'BEGIN %'
				AND UPPER(LTRIM(DIGEST_TEXT)) <> 'COMMIT'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'COMMIT %'
				AND UPPER(LTRIM(DIGEST_TEXT)) <> 'ROLLBACK'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'ROLLBACK %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'START TRANSACTION%'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'CREATE %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'DROP %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'ALTER %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'TRUNCATE %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'GRANT %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'REVOKE %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'FLUSH %'
				AND UPPER(LTRIM(DIGEST_TEXT)) NOT LIKE 'SELECT @@%'
				AND LOWER(DIGEST_TEXT) NOT LIKE '%performance_schema%'
				AND LOWER(DIGEST_TEXT) NOT LIKE '%information_schema%'
			)
		)`
}

// AggregateSlowDigestItems merges duplicate (schema_name, digest) rows (such as
// PostgreSQL multi-user pg_stat_statements rows or TiDB multi-instance cluster
// rows) deterministically before delta calculation or ranking.
func AggregateSlowDigestItems(items []model.DBDiagSlowDigestItem) []model.DBDiagSlowDigestItem {
	if len(items) == 0 {
		return []model.DBDiagSlowDigestItem{}
	}
	type key struct {
		schema string
		digest string
	}
	byKey := make(map[key]*model.DBDiagSlowDigestItem, len(items))
	order := make([]key, 0, len(items))
	for _, item := range items {
		k := key{schema: item.SchemaName, digest: item.Digest}
		existing, ok := byKey[k]
		if !ok {
			cp := item
			if item.DigestText != nil {
				txt := *item.DigestText
				cp.DigestText = &txt
			}
			if item.SharedBlksRead != nil {
				v := *item.SharedBlksRead
				cp.SharedBlksRead = &v
			}
			if item.SharedBlksHit != nil {
				v := *item.SharedBlksHit
				cp.SharedBlksHit = &v
			}
			if item.CopTaskCount != nil {
				v := *item.CopTaskCount
				cp.CopTaskCount = &v
			}
			if item.AvgProcessedKeys != nil {
				v := *item.AvgProcessedKeys
				cp.AvgProcessedKeys = &v
			}
			byKey[k] = &cp
			order = append(order, k)
			continue
		}

		prevCount := existing.CountStar
		existing.CountStar += item.CountStar
		existing.TotalLatencyMs = model.RoundTwoDecimals(existing.TotalLatencyMs + item.TotalLatencyMs)
		if existing.CountStar > 0 {
			existing.AvgLatencyMs = model.RoundTwoDecimals(existing.TotalLatencyMs / float64(existing.CountStar))
		}
		if item.MaxLatencyMs > existing.MaxLatencyMs {
			existing.MaxLatencyMs = item.MaxLatencyMs
		}
		existing.RowsExamined += item.RowsExamined
		existing.RowsSent += item.RowsSent
		existing.CreatedTmpDiskTables += item.CreatedTmpDiskTables
		existing.FullScanCount += item.FullScanCount
		if existing.DigestText == nil && item.DigestText != nil && !existing.TextUnavailable {
			txt := *item.DigestText
			existing.DigestText = &txt
		}
		if item.TextUnavailable {
			existing.DigestText = nil
			existing.TextUnavailable = true
		}
		if item.SharedBlksRead != nil {
			if existing.SharedBlksRead == nil {
				v := *item.SharedBlksRead
				existing.SharedBlksRead = &v
			} else {
				*existing.SharedBlksRead += *item.SharedBlksRead
			}
		}
		if item.SharedBlksHit != nil {
			if existing.SharedBlksHit == nil {
				v := *item.SharedBlksHit
				existing.SharedBlksHit = &v
			} else {
				*existing.SharedBlksHit += *item.SharedBlksHit
			}
		}
		if item.CopTaskCount != nil {
			if existing.CopTaskCount == nil {
				v := *item.CopTaskCount
				existing.CopTaskCount = &v
			} else {
				*existing.CopTaskCount += *item.CopTaskCount
			}
		}
		if item.AvgProcessedKeys != nil {
			if existing.AvgProcessedKeys == nil {
				v := *item.AvgProcessedKeys
				existing.AvgProcessedKeys = &v
			} else if existing.CountStar > 0 {
				weighted := ((*existing.AvgProcessedKeys)*float64(prevCount) + (*item.AvgProcessedKeys)*float64(item.CountStar)) / float64(existing.CountStar)
				v := model.RoundTwoDecimals(weighted)
				existing.AvgProcessedKeys = &v
			}
		}
	}

	out := make([]model.DBDiagSlowDigestItem, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	return out
}

// SortSlowDigestItems deterministically orders digest items by the validated sort key.
func SortSlowDigestItems(items []model.DBDiagSlowDigestItem, sortBy string) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		switch sortBy {
		case model.DBSlowQuerySortAvgLatency:
			if a.AvgLatencyMs != b.AvgLatencyMs {
				return a.AvgLatencyMs > b.AvgLatencyMs
			}
		case model.DBSlowQuerySortCount:
			if a.CountStar != b.CountStar {
				return a.CountStar > b.CountStar
			}
		case model.DBSlowQuerySortRowsExamined:
			if a.RowsExamined != b.RowsExamined {
				return a.RowsExamined > b.RowsExamined
			}
			// PostgreSQL pg_stat_statements reports retrieved/affected rows in RowsSent
			// rather than engine-side rows examined; keep Go sort aligned with SQL.
			if a.RowsExamined == 0 && b.RowsExamined == 0 && a.RowsSent != b.RowsSent {
				return a.RowsSent > b.RowsSent
			}
		case model.DBSlowQuerySortFullScan:
			if a.FullScanCount != b.FullScanCount {
				return a.FullScanCount > b.FullScanCount
			}
		}
		if a.TotalLatencyMs != b.TotalLatencyMs {
			return a.TotalLatencyMs > b.TotalLatencyMs
		}
		if a.SchemaName != b.SchemaName {
			return a.SchemaName < b.SchemaName
		}
		return a.Digest < b.Digest
	})
}

// CollectSlowQueries dispatches a focused read-only Top SQL digest query across
// MySQL/Percona/MariaDB, PostgreSQL 14-17, and TiDB v7.5+/v8.5+.
func (m *MultiEngineCollector) CollectSlowQueries(
	ctx context.Context,
	engine, rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	opts SlowQueryCollectOptions,
) (SlowQueryCollectResult, error) {
	norm := normalizeSlowQueryCollectOpts(opts)
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBDiagEngineMySQL:
		return m.mysql.CollectSlowQueries(ctx, rawDSN, policy, pin, norm)
	case model.DBDiagEnginePostgreSQL:
		return m.pg.CollectSlowQueries(ctx, rawDSN, policy, pin, norm)
	case model.DBDiagEngineTiDB:
		return m.tidb.CollectSlowQueries(ctx, rawDSN, policy, pin, norm)
	default:
		return SlowQueryCollectResult{}, ErrUnsupportedEngine
	}
}

// CollectSlowQueries opens a pinned read-only MySQL/Percona/MariaDB connection
// and queries performance_schema.events_statements_summary_by_digest strictly
// without QUERY_SAMPLE_TEXT.
func (c *MySQLCollector) CollectSlowQueries(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	opts SlowQueryCollectOptions,
) (SlowQueryCollectResult, error) {
	now := c.now().UTC()
	db, err := c.openDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return SlowQueryCollectResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return SlowQueryCollectResult{}, ErrTargetUnreachable
	}
	if info.Flavor == model.DBDiagFlavorTiDB {
		return SlowQueryCollectResult{}, ErrUnsupportedEngine
	}

	summary, err := CollectMySQLSlowDigestsWithOptions(ctx, db, opts)
	if err != nil || ctx.Err() != nil {
		return SlowQueryCollectResult{}, ErrTargetUnreachable
	}
	return SlowQueryCollectResult{
		Server:      info,
		CapturedAt:  now,
		SlowDigests: summary,
	}, nil
}

// CollectMySQLSlowDigestsWithOptions queries top-N normalized statement digests
// with allowlisted ordering and optional parameterized SCHEMA_NAME filtering.
func CollectMySQLSlowDigestsWithOptions(
	ctx context.Context,
	db *sql.DB,
	opts SlowQueryCollectOptions,
) (model.DBDiagSlowDigestsSummary, error) {
	norm := normalizeSlowQueryCollectOpts(opts)
	out := model.DBDiagSlowDigestsSummary{
		Status: model.DBDiagCapUnknown,
		Items:  []model.DBDiagSlowDigestItem{},
	}

	psEnabled, psErr := isPerformanceSchemaEnabled(ctx, db)
	if psErr != nil {
		return out, psErr
	}
	if !psEnabled {
		out.Status = model.DBDiagCapDisabled
		return out, nil
	}

	orderBy := "SUM_TIMER_WAIT DESC"
	switch norm.SortBy {
	case model.DBSlowQuerySortAvgLatency:
		orderBy = "AVG_TIMER_WAIT DESC, SUM_TIMER_WAIT DESC"
	case model.DBSlowQuerySortCount:
		orderBy = "COUNT_STAR DESC, SUM_TIMER_WAIT DESC"
	case model.DBSlowQuerySortRowsExamined:
		orderBy = "SUM_ROWS_EXAMINED DESC, SUM_TIMER_WAIT DESC"
	case model.DBSlowQuerySortFullScan:
		orderBy = "(COALESCE(SUM_NO_INDEX_USED, 0) + COALESCE(SUM_NO_GOOD_INDEX_USED, 0)) DESC, SUM_TIMER_WAIT DESC"
	}

	whereClause := "WHERE DIGEST IS NOT NULL AND DIGEST <> ''"
	args := make([]any, 0, 2)
	if !norm.IncludeSystem {
		whereClause += mysqlSlowDigestNoiseFilterSQL()
	}
	if norm.SchemaFilter != "" {
		whereClause += " AND SCHEMA_NAME = ?"
		args = append(args, norm.SchemaFilter)
	}
	args = append(args, norm.Limit)

	query := fmt.Sprintf(`
		SELECT COALESCE(SCHEMA_NAME, ''),
		       COALESCE(DIGEST, ''),
		       DIGEST_TEXT,
		       COALESCE(COUNT_STAR, 0),
		       COALESCE(SUM_TIMER_WAIT, 0),
		       COALESCE(AVG_TIMER_WAIT, 0),
		       COALESCE(MAX_TIMER_WAIT, 0),
		       COALESCE(SUM_ROWS_EXAMINED, 0),
		       COALESCE(SUM_ROWS_SENT, 0),
		       COALESCE(SUM_CREATED_TMP_DISK_TABLES, 0),
		       COALESCE(SUM_NO_INDEX_USED, 0) + COALESCE(SUM_NO_GOOD_INDEX_USED, 0)
		FROM performance_schema.events_statements_summary_by_digest
		%s
		ORDER BY %s
		LIMIT ?
	`, whereClause, orderBy)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		if isMySQLAccessDenied(err) {
			out.Status = model.DBDiagCapDenied
			return out, nil
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			out.Status = model.DBDiagCapUnsupported
			return out, nil
		}
		return out, nil
	}
	defer rows.Close()

	items := make([]model.DBDiagSlowDigestItem, 0, norm.Limit)
	for rows.Next() {
		var (
			schemaName, digest                                    string
			digestText                                            sql.NullString
			countStar, sumPico, avgPico, maxPico                  uint64
			rowsExamined, rowsSent, createdTmpDisk, fullScanCount uint64
		)
		if scanErr := rows.Scan(
			&schemaName, &digest, &digestText,
			&countStar, &sumPico, &avgPico, &maxPico,
			&rowsExamined, &rowsSent, &createdTmpDisk, &fullScanCount,
		); scanErr != nil {
			if ctx.Err() != nil || isMySQLTransportOrTimeoutError(scanErr) {
				return out, scanErr
			}
			return out, nil
		}
		safeText, unavailable := SanitizeNativeDigestText(digestText.String, digestText.Valid)
		cleanSchema := sanitizeBoundedText(schemaName, maxSanitizedFieldLength)
		if !norm.IncludeSystem && IsSystemOrNoiseSlowDigest(cleanSchema, safeText) {
			continue
		}
		items = append(items, model.DBDiagSlowDigestItem{
			SchemaName:           cleanSchema,
			Digest:               sanitizeBoundedText(digest, 64),
			DigestText:           safeText,
			TextUnavailable:      unavailable,
			CountStar:            countStar,
			TotalLatencyMs:       picoToMs(sumPico),
			AvgLatencyMs:         picoToMs(avgPico),
			MaxLatencyMs:         picoToMs(maxPico),
			RowsExamined:         rowsExamined,
			RowsSent:             rowsSent,
			CreatedTmpDiskTables: createdTmpDisk,
			FullScanCount:        fullScanCount,
		})
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		return out, nil
	}
	agg := AggregateSlowDigestItems(items)
	SortSlowDigestItems(agg, norm.SortBy)
	if len(agg) > norm.Limit {
		agg = agg[:norm.Limit]
	}
	out.Status = model.DBDiagCapAvailable
	out.Items = agg
	return out, nil
}

// CollectSlowQueries opens a pinned read-only PostgreSQL connection and queries
// pg_stat_statements strictly without selecting pg_stat_statements.query.
func (c *PGCollector) CollectSlowQueries(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	opts SlowQueryCollectOptions,
) (SlowQueryCollectResult, error) {
	now := c.now().UTC()
	conn, err := c.openConn(ctx, rawDSN, policy, &pin, true)
	if err != nil {
		return SlowQueryCollectResult{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	info, err := DetectPGServerInfo(ctx, conn)
	if err != nil || ctx.Err() != nil {
		return SlowQueryCollectResult{}, ErrTargetUnreachable
	}
	if policy.IsProduction {
		privs, pErr := InspectPGPrivileges(ctx, conn)
		if pErr != nil || ctx.Err() != nil {
			return SlowQueryCollectResult{}, ErrTargetUnreachable
		}
		assessment := EvaluatePGPrivilegeAssessment(privs, model.DBDiagCredKindDiagnosticRO)
		if assessment.Overprivileged || assessment.Indeterminate {
			return SlowQueryCollectResult{}, ErrCredentialOverprivileged
		}
	}

	summary, err := CollectPGSlowDigestsWithOptions(ctx, conn, opts)
	if err != nil || ctx.Err() != nil {
		return SlowQueryCollectResult{}, ErrTargetUnreachable
	}
	return SlowQueryCollectResult{
		Server:      info,
		CapturedAt:  now,
		SlowDigests: summary,
	}, nil
}

// CollectPGSlowDigestsWithOptions queries aggregated queryid-only metrics from
// pg_stat_statements with optional parameterized datname filtering.
func CollectPGSlowDigestsWithOptions(
	ctx context.Context,
	conn *pgx.Conn,
	opts SlowQueryCollectOptions,
) (model.DBDiagSlowDigestsSummary, error) {
	norm := normalizeSlowQueryCollectOpts(opts)
	out := model.DBDiagSlowDigestsSummary{
		Status: model.DBDiagCapUnknown,
		Items:  []model.DBDiagSlowDigestItem{},
	}
	capStatus, _, err := probePGStatStatementsCapability(ctx, conn)
	if err != nil {
		return out, err
	}
	if capStatus != model.DBDiagCapAvailable {
		out.Status = capStatus
		return out, nil
	}
	extSchema, found, err := lookupPGStatStatementsSchema(ctx, conn)
	if err != nil || !found {
		out.Status = model.DBDiagCapUnsupported
		return out, err
	}
	ident := pgx.Identifier{extSchema, "pg_stat_statements"}.Sanitize()

	orderBy := "SUM(COALESCE(s.total_exec_time, 0)) DESC"
	switch norm.SortBy {
	case model.DBSlowQuerySortAvgLatency:
		orderBy = "CASE WHEN SUM(COALESCE(s.calls, 0)) > 0 THEN SUM(COALESCE(s.total_exec_time, 0)) / SUM(COALESCE(s.calls, 0)) ELSE 0 END DESC"
	case model.DBSlowQuerySortCount:
		orderBy = "SUM(COALESCE(s.calls, 0)) DESC, SUM(COALESCE(s.total_exec_time, 0)) DESC"
	case model.DBSlowQuerySortRowsExamined:
		orderBy = "SUM(COALESCE(s.rows, 0)) DESC, SUM(COALESCE(s.total_exec_time, 0)) DESC"
	}

	whereClause := "WHERE s.queryid IS NOT NULL"
	args := make([]any, 0, 2)
	if norm.SchemaFilter != "" {
		args = append(args, norm.SchemaFilter)
		whereClause += fmt.Sprintf(" AND COALESCE(d.datname, s.dbid::text) = $%d", len(args))
	}
	args = append(args, norm.Limit)
	limitParam := len(args)

	query := fmt.Sprintf(`
		SELECT COALESCE(d.datname, s.dbid::text) AS db_name,
		       COALESCE(s.queryid::text, '') AS qid,
		       COALESCE(SUM(s.calls), 0)::bigint,
		       COALESCE(SUM(s.total_exec_time), 0),
		       COALESCE(MAX(s.max_exec_time), 0),
		       COALESCE(SUM(s.rows), 0)::bigint,
		       COALESCE(SUM(s.shared_blks_read), 0)::bigint,
		       COALESCE(SUM(s.shared_blks_hit), 0)::bigint
		FROM %s s
		LEFT JOIN pg_catalog.pg_database d ON d.oid = s.dbid
		%s
		GROUP BY COALESCE(d.datname, s.dbid::text), COALESCE(s.queryid::text, '')
		ORDER BY %s
		LIMIT $%d
	`, ident, whereClause, orderBy, limitParam)

	rows, qErr := conn.Query(ctx, query, args...)
	if qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return out, qErr
		}
		if isPGPermissionDenied(qErr) {
			out.Status = model.DBDiagCapDenied
		} else if isPGPrerequisiteState(qErr) {
			out.Status = model.DBDiagCapDisabled
		} else if isPGUndefinedObject(qErr) {
			out.Status = model.DBDiagCapUnsupported
		}
		return out, nil
	}
	defer rows.Close()

	items := make([]model.DBDiagSlowDigestItem, 0, norm.Limit)
	for rows.Next() {
		var (
			datname, queryID                 string
			calls, rowCnt, blksRead, blksHit int64
			totalMs, maxMs                   float64
		)
		if scanErr := rows.Scan(&datname, &queryID, &calls, &totalMs, &maxMs, &rowCnt, &blksRead, &blksHit); scanErr != nil {
			return out, scanErr
		}
		var callsU, rowsU, readU, hitU uint64
		if calls > 0 {
			callsU = uint64(calls)
		}
		if rowCnt > 0 {
			rowsU = uint64(rowCnt)
		}
		if blksRead > 0 {
			readU = uint64(blksRead)
		}
		if blksHit > 0 {
			hitU = uint64(blksHit)
		}
		meanMs := 0.0
		if callsU > 0 {
			meanMs = totalMs / float64(callsU)
		}
		items = append(items, model.DBDiagSlowDigestItem{
			SchemaName:      sanitizeBoundedText(datname, maxSanitizedFieldLength),
			Digest:          sanitizeBoundedText(queryID, 64),
			DigestText:      nil,
			TextUnavailable: true,
			CountStar:       callsU,
			TotalLatencyMs:  model.RoundTwoDecimals(totalMs),
			AvgLatencyMs:    model.RoundTwoDecimals(meanMs),
			MaxLatencyMs:    model.RoundTwoDecimals(maxMs),
			RowsSent:        rowsU,
			SharedBlksRead:  &readU,
			SharedBlksHit:   &hitU,
		})
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	SortSlowDigestItems(items, norm.SortBy)
	out.Status = model.DBDiagCapAvailable
	out.Items = items
	return out, nil
}

// CollectSlowQueries opens a pinned read-only TiDB connection and queries
// INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY (falling back to
// STATEMENTS_SUMMARY) strictly without QUERY_SAMPLE_TEXT.
func (c *TiDBCollector) CollectSlowQueries(
	ctx context.Context,
	rawDSN string,
	policy DSNPolicy,
	pin TargetPin,
	opts SlowQueryCollectOptions,
) (SlowQueryCollectResult, error) {
	now := c.now().UTC()
	db, err := c.openDB(ctx, rawDSN, policy, &pin)
	if err != nil {
		return SlowQueryCollectResult{}, err
	}
	defer func() { _ = db.Close() }()

	info, err := DetectMySQLFlavor(ctx, db)
	if err != nil || ctx.Err() != nil {
		return SlowQueryCollectResult{}, ErrTargetUnreachable
	}
	if info.Flavor != model.DBDiagFlavorTiDB {
		return SlowQueryCollectResult{}, ErrUnsupportedEngine
	}

	summary, err := CollectTiDBSlowDigestsWithOptions(ctx, db, opts)
	if err != nil || ctx.Err() != nil {
		return SlowQueryCollectResult{}, ErrTargetUnreachable
	}
	return SlowQueryCollectResult{
		Server:      info,
		CapturedAt:  now,
		SlowDigests: summary,
	}, nil
}

// CollectTiDBSlowDigestsWithOptions queries top-N TiDB statement digests with
// allowlisted ordering and optional parameterized SCHEMA_NAME filtering.
func CollectTiDBSlowDigestsWithOptions(
	ctx context.Context,
	db *sql.DB,
	opts SlowQueryCollectOptions,
) (model.DBDiagSlowDigestsSummary, error) {
	norm := normalizeSlowQueryCollectOpts(opts)
	out := model.DBDiagSlowDigestsSummary{
		Status: model.DBDiagCapUnknown,
		Items:  []model.DBDiagSlowDigestItem{},
	}
	items, err := queryTiDBStatementsSummaryWithOptions(ctx, db, "INFORMATION_SCHEMA.CLUSTER_STATEMENTS_SUMMARY", "cluster", norm)
	if err != nil {
		if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
			return out, err
		}
		if isMySQLTableOrSyntaxUnsupported(err) {
			items, err = queryTiDBStatementsSummaryWithOptions(ctx, db, "INFORMATION_SCHEMA.STATEMENTS_SUMMARY", "single_node", norm)
			if err != nil {
				if ctx.Err() != nil || isMySQLTransportOrTimeoutError(err) {
					return out, err
				}
				out.Status = classifyMySQLPanelErr(err)
				return out, nil
			}
		} else {
			out.Status = classifyMySQLPanelErr(err)
			return out, nil
		}
	}
	agg := AggregateSlowDigestItems(items)
	SortSlowDigestItems(agg, norm.SortBy)
	if len(agg) > norm.Limit {
		agg = agg[:norm.Limit]
	}
	out.Status = model.DBDiagCapAvailable
	out.Items = agg
	return out, nil
}

func queryTiDBStatementsSummaryWithOptions(
	ctx context.Context,
	db *sql.DB,
	tableName, scope string,
	norm SlowQueryCollectOptions,
) ([]model.DBDiagSlowDigestItem, error) {
	orderBy := "sum_lat DESC, schema_key ASC, digest_key ASC"
	switch norm.SortBy {
	case model.DBSlowQuerySortAvgLatency:
		orderBy = "CASE WHEN sum_exec > 0 THEN sum_lat / sum_exec ELSE 0 END DESC, sum_lat DESC, schema_key ASC, digest_key ASC"
	case model.DBSlowQuerySortCount:
		orderBy = "sum_exec DESC, sum_lat DESC, schema_key ASC, digest_key ASC"
	case model.DBSlowQuerySortRowsExamined:
		orderBy = "sum_proc_keys DESC, sum_lat DESC, schema_key ASC, digest_key ASC"
	}
	whereClause := "WHERE DIGEST IS NOT NULL AND DIGEST <> ''"
	args := make([]any, 0, 2)
	if !norm.IncludeSystem {
		whereClause += mysqlSlowDigestNoiseFilterSQL()
	}
	if norm.SchemaFilter != "" {
		whereClause += " AND SCHEMA_NAME = ?"
		args = append(args, norm.SchemaFilter)
	}
	args = append(args, norm.Limit)

	// Group complete (SCHEMA_NAME, DIGEST) rows across TiDB nodes BEFORE ranking
	// and limiting so multi-node leaders are never truncated before aggregation.
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT COALESCE(SCHEMA_NAME, '') AS schema_key,
		       COALESCE(DIGEST, '') AS digest_key,
		       MAX(DIGEST_TEXT) AS sample_digest_text,
		       COALESCE(SUM(COALESCE(EXEC_COUNT, 0)), 0) AS sum_exec,
		       COALESCE(SUM(COALESCE(SUM_LATENCY, 0)), 0) AS sum_lat,
		       COALESCE(MAX(COALESCE(MAX_LATENCY, 0)), 0) AS max_lat,
		       COALESCE(SUM(COALESCE(SUM_COP_TASK_NUM, 0)), 0) AS sum_cop,
		       COALESCE(SUM(COALESCE(AVG_PROCESSED_KEYS, 0) * COALESCE(EXEC_COUNT, 0)), 0) AS sum_proc_keys
		FROM %s
		%s
		GROUP BY COALESCE(SCHEMA_NAME, ''), COALESCE(DIGEST, '')
		ORDER BY %s
		LIMIT ?
	`, tableName, whereClause, orderBy), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]model.DBDiagSlowDigestItem, 0, norm.Limit)
	for rows.Next() {
		var (
			schemaName, digest           string
			digestText                   sql.NullString
			execCount, sumNs, maxNs, cop uint64
			sumProcKeys                  float64
		)
		if scanErr := rows.Scan(&schemaName, &digest, &digestText, &execCount, &sumNs, &maxNs, &cop, &sumProcKeys); scanErr != nil {
			return nil, scanErr
		}
		safeText, unavailable := SanitizeNativeDigestText(digestText.String, digestText.Valid)
		cleanSchema := sanitizeBoundedText(schemaName, maxSanitizedFieldLength)
		if !norm.IncludeSystem && IsSystemOrNoiseSlowDigest(cleanSchema, safeText) {
			continue
		}
		copCopy := cop
		totalMs := nanoToMs(sumNs)
		avgMs := 0.0
		avgKeys := 0.0
		if execCount > 0 {
			avgMs = model.RoundTwoDecimals(totalMs / float64(execCount))
			avgKeys = model.RoundTwoDecimals(sumProcKeys / float64(execCount))
		}
		var rowsExamined uint64
		if sumProcKeys > 0 {
			rowsExamined = uint64(math.Round(sumProcKeys))
		}
		items = append(items, model.DBDiagSlowDigestItem{
			SchemaName:       cleanSchema,
			Digest:           sanitizeBoundedText(digest, 64),
			DigestText:       safeText,
			TextUnavailable:  unavailable,
			CountStar:        execCount,
			TotalLatencyMs:   totalMs,
			AvgLatencyMs:     avgMs,
			MaxLatencyMs:     nanoToMs(maxNs),
			RowsExamined:     rowsExamined,
			CopTaskCount:     &copCopy,
			AvgProcessedKeys: &avgKeys,
			Scope:            scope,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
