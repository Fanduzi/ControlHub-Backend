package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

func (s *SQLPrecheckInspector) openMySQLReadDB(dsn string) (*sql.DB, func(), error) {
	if s.mysqlDBOpener != nil {
		return s.mysqlDBOpener(dsn)
	}
	if s.poolCache != nil {
		return s.poolCache.AcquireMySQL(dsn)
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	return db, func() { _ = db.Close() }, nil
}

func isMySQLSystemSchema(schema string) bool {
	switch strings.ToLower(strings.TrimSpace(schema)) {
	case "mysql", "information_schema", "performance_schema", "sys":
		return true
	default:
		return false
	}
}

// fetchMySQLTableMetadata executes strictly parameterized read-only catalog
// SELECT queries inside ReadOnly:true + Rollback(). Never calls tx.Exec.
// System schemas and empty schemas are excluded before querying so they never
// leak catalog data or fabricate false missing-table observations.
func (s *SQLPrecheckInspector) fetchMySQLTableMetadata(
	ctx context.Context,
	dsn, defaultDB string,
	refs []sqllint.TableRef,
) ([]model.TableImpactSummary, []sqllint.TableRef, error) {
	queryable := make([]sqllint.TableRef, 0, len(refs))
	schemas := make([]string, 0, len(refs))
	for _, ref := range refs {
		schema := strings.TrimSpace(ref.Schema)
		if schema == "" {
			schema = defaultDB
		}
		if schema == "" || isMySQLSystemSchema(strings.TrimSpace(schema)) {
			continue
		}
		queryable = append(queryable, ref)
		schemas = append(schemas, schema)
	}
	if len(queryable) == 0 {
		return []model.TableImpactSummary{}, nil, nil
	}

	db, release, err := s.openMySQLReadDB(dsn)
	if err != nil {
		return nil, nil, err
	}
	defer release()

	tx, err := beginMySQLReadOnlyTx(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	out := make([]model.TableImpactSummary, 0, len(queryable))
	for i, ref := range queryable {
		schema := schemas[i]
		sum := model.TableImpactSummary{
			Schema:    schema,
			TableName: ref.Table,
		}

		var (
			tblSchema, tblName, engine string
			estRows, dataLen, idxLen   int64
		)
		rowErr := tx.QueryRowContext(ctx, `
			SELECT TABLE_SCHEMA, TABLE_NAME, COALESCE(ENGINE, ''), COALESCE(TABLE_ROWS, 0),
			       COALESCE(DATA_LENGTH, 0), COALESCE(INDEX_LENGTH, 0)
			FROM information_schema.TABLES
			WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND TABLE_TYPE = 'BASE TABLE'
			LIMIT 1
		`, schema, ref.Table).Scan(&tblSchema, &tblName, &engine, &estRows, &dataLen, &idxLen)
		if errors.Is(rowErr, sql.ErrNoRows) {
			out = append(out, sum)
			continue
		}
		if rowErr != nil {
			return nil, nil, rowErr
		}
		sum.Schema = tblSchema
		sum.TableName = tblName
		sum.Exists = true
		sum.Engine = engine
		sum.EstimatedRows = max(estRows, 0)
		sum.DataBytes = max(dataLen, 0)
		sum.IndexBytes = max(idxLen, 0)

		idxRows, idxErr := tx.QueryContext(ctx, `
			SELECT INDEX_NAME, NON_UNIQUE, COALESCE(COLUMN_NAME, '')
			FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
			ORDER BY INDEX_NAME ASC, SEQ_IN_INDEX ASC
			LIMIT 256
		`, tblSchema, tblName)
		if idxErr != nil {
			return nil, nil, idxErr
		}
		byIdx := make(map[string]*model.TableIndexSummary)
		order := make([]string, 0)
		for idxRows.Next() {
			var idxName string
			var nonUnique int
			var colName sql.NullString
			if scanErr := idxRows.Scan(&idxName, &nonUnique, &colName); scanErr != nil {
				_ = idxRows.Close()
				return nil, nil, scanErr
			}
			entry, ok := byIdx[idxName]
			if !ok {
				if len(order) >= model.MaxLiveTableIndexes {
					continue
				}
				entry = &model.TableIndexSummary{
					Name:    idxName,
					Unique:  nonUnique == 0,
					Primary: strings.EqualFold(idxName, "PRIMARY"),
				}
				byIdx[idxName] = entry
				order = append(order, idxName)
			}
			if colName.Valid && colName.String != "" {
				entry.Columns = append(entry.Columns, colName.String)
			}
		}
		if rErr := idxRows.Err(); rErr != nil {
			_ = idxRows.Close()
			return nil, nil, rErr
		}
		_ = idxRows.Close()
		for _, name := range order {
			sum.Indexes = append(sum.Indexes, *byIdx[name])
		}
		sum.IndexCount = len(sum.Indexes)
		out = append(out, sum)
	}
	return out, queryable, nil
}

// fetchPGTableMetadata executes strictly parameterized read-only pg_catalog
// lookups inside pgx.ReadOnly + Rollback() with pinned search_path and timeout.
func (s *SQLPrecheckInspector) fetchPGTableMetadata(
	ctx context.Context,
	cfg *pgx.ConnConfig,
	pinnedSchema string,
	refs []sqllint.TableRef,
) ([]model.TableImpactSummary, []sqllint.TableRef, error) {
	if cfg == nil {
		return nil, nil, ErrQueryBackendFailure
	}
	queryable := make([]sqllint.TableRef, 0, len(refs))
	schemas := make([]string, 0, len(refs))
	for _, ref := range refs {
		schema := strings.TrimSpace(ref.Schema)
		if schema == "" {
			schema = strings.TrimSpace(pinnedSchema)
		}
		if schema == "" || slices.Contains(pgExcludedSchemas(), strings.ToLower(schema)) || strings.HasPrefix(strings.ToLower(schema), "pg_") {
			continue
		}
		queryable = append(queryable, ref)
		schemas = append(schemas, schema)
	}
	if len(queryable) == 0 {
		return []model.TableImpactSummary{}, nil, nil
	}

	var (
		pool    *pgxpool.Pool
		release func()
		err     error
	)
	switch {
	case s.pgPoolOpener != nil:
		pool, err = s.pgPoolOpener(ctx, cfg)
		if err == nil {
			release = pool.Close
		}
	case s.poolCache != nil:
		pool, release, err = s.poolCache.AcquirePG(ctx, cfg)
	default:
		pool, err = OpenPostgresPool(ctx, cfg)
		if err == nil {
			release = pool.Close
		}
	}
	if err != nil {
		return nil, nil, err
	}
	defer release()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Release()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), pgExecCleanupWindow)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()

	if _, err := tx.Exec(ctx, `SELECT pg_catalog.set_config('search_path', $1, true)`, pgQuoteIdent(pinnedSchema)+",pg_catalog"); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_catalog.set_config('TimeZone', 'UTC', true)`); err != nil {
		return nil, nil, err
	}
	if err := armExplainStatementTimeout(ctx, tx); err != nil {
		return nil, nil, err
	}

	out := make([]model.TableImpactSummary, 0, len(queryable))
	for i, ref := range queryable {
		schema := schemas[i]
		sum := model.TableImpactSummary{
			Schema:    schema,
			TableName: ref.Table,
		}

		var (
			oid                      uint32
			relName                  string
			estRows, relBytes, ixBts int64
		)
		rowErr := tx.QueryRow(ctx, `
			SELECT c.oid, c.relname,
			       GREATEST(c.reltuples::bigint, 0),
			       COALESCE(pg_catalog.pg_relation_size(c.oid), 0),
			       COALESCE(pg_catalog.pg_indexes_size(c.oid), 0)
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p')
			LIMIT 1
		`, schema, ref.Table).Scan(&oid, &relName, &estRows, &relBytes, &ixBts)
		if errors.Is(rowErr, pgx.ErrNoRows) {
			out = append(out, sum)
			continue
		}
		if rowErr != nil {
			return nil, nil, rowErr
		}
		sum.TableName = relName
		sum.Exists = true
		sum.Engine = "postgresql"
		sum.EstimatedRows = max(estRows, 0)
		sum.DataBytes = max(relBytes, 0)
		sum.IndexBytes = max(ixBts, 0)

		idxRows, idxErr := tx.Query(ctx, `
			SELECT ic.relname, i.indisunique, i.indisprimary
			FROM pg_catalog.pg_index i
			JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
			WHERE i.indrelid = $1 AND i.indisvalid = true
			ORDER BY ic.relname ASC
			LIMIT $2
		`, oid, model.MaxLiveTableIndexes)
		if idxErr != nil {
			return nil, nil, idxErr
		}
		for idxRows.Next() {
			var idxName string
			var isUnique, isPrimary bool
			if scanErr := idxRows.Scan(&idxName, &isUnique, &isPrimary); scanErr != nil {
				idxRows.Close()
				return nil, nil, scanErr
			}
			sum.Indexes = append(sum.Indexes, model.TableIndexSummary{
				Name:    idxName,
				Unique:  isUnique,
				Primary: isPrimary,
			})
		}
		if rErr := idxRows.Err(); rErr != nil {
			idxRows.Close()
			return nil, nil, rErr
		}
		idxRows.Close()
		sum.IndexCount = len(sum.Indexes)
		out = append(out, sum)
	}
	return out, queryable, nil
}

func (s *SQLPrecheckInspector) registerActivePrecheck(
	ctx context.Context,
	target model.QueryTarget,
	actor AuthenticatedUser,
	database, schema string,
	cancel context.CancelFunc,
) func() {
	if s.activeQueries == nil {
		return func() {}
	}
	identity := model.QueryExecutionIdentity{
		Kind: model.QueryExecutionActorUser,
		ID:   actor.ID,
	}
	meta := buildActiveQueryMeta(ctx, target, identity, database, schema, s.clock.Now().UTC())
	_, unregister := s.activeQueries.Register(meta, cancel)
	return unregister
}

func limitTableRefs(refs []sqllint.TableRef, capN int) []sqllint.TableRef {
	if len(refs) <= capN {
		return refs
	}
	return refs[:capN]
}

func targetEnvTierString(t model.QueryTarget) string {
	if tier := strings.ToLower(strings.TrimSpace(t.EnvironmentTier)); tier != "" {
		return tier
	}
	if t.IsProductionEnvironment() {
		return model.EnvironmentTierProduction
	}
	env := strings.ToLower(strings.TrimSpace(t.ConnectionContext.Environment))
	switch env {
	case model.EnvironmentTierStaging, model.EnvironmentTierDevelopment, model.EnvironmentTierTest:
		return env
	default:
		return model.EnvironmentTierProduction
	}
}

func evaluateTierAFindings(refs []sqllint.TableRef, tables []model.TableImpactSummary, highRowsThresh int64) []sqllint.Finding {
	if highRowsThresh <= 0 {
		highRowsThresh = precheckHighRowsThresh
	}
	var findings []sqllint.Finding
	for i, tbl := range tables {
		var ref sqllint.TableRef
		if i < len(refs) {
			ref = refs[i]
		}
		if !tbl.Exists {
			if !ref.ExpectsExisting {
				continue
			}
			findings = append(findings, sqllint.Finding{
				RuleCode:       sqllint.RuleLiveTargetTableMissing,
				Severity:       sqllint.SeverityMedium,
				Category:       sqllint.CategorySchema,
				StatementIndex: ref.StmtIndex,
				Message:        fmt.Sprintf("Referenced base table %q was not found in target catalog", tbl.TableName),
				Suggestion:     "Verify target database/schema selection and table name spelling.",
			})
			continue
		}
		if ref.Mutating && tbl.EstimatedRows >= highRowsThresh {
			findings = append(findings, sqllint.Finding{
				RuleCode:       sqllint.RuleLiveImpactHighRows,
				Severity:       sqllint.SeverityHigh,
				Category:       sqllint.CategoryPerformance,
				StatementIndex: ref.StmtIndex,
				Message:        fmt.Sprintf("Target table %q has approximately %d estimated rows (threshold %d); DDL/DML impact is high", tbl.TableName, tbl.EstimatedRows, highRowsThresh),
				Suggestion:     "Schedule during a low-traffic window, verify index selectivity, and batch writes.",
			})
		}
	}
	return findings
}

func summarizeNormalizedExplain(
	cand sqllint.ExplainCandidate,
	nodes []model.ExplainNode,
	risks []model.ExplainRisk,
	truncated bool,
	highRowsThresh int64,
	highRowsEnabled bool,
) (model.StatementExplainImpact, []sqllint.Finding) {
	if highRowsThresh <= 0 {
		highRowsThresh = precheckHighRowsThresh
	}
	batchRowsThresh := uint64(precheckMedRowsThresh)
	highThreshU64 := uint64(highRowsThresh)
	fullScanHighThresh := batchRowsThresh
	if highThreshU64 < fullScanHighThresh {
		fullScanHighThresh = highThreshU64
	}
	item := model.StatementExplainImpact{
		StatementIndex: cand.StatementIndex,
		Kind:           cand.Kind,
		Status:         model.ExplainImpactStatusSucceeded,
		Nodes:          nodes,
		Risks:          risks,
		Truncated:      truncated,
	}
	var maxRows uint64
	hasRows := false
	for _, n := range nodes {
		if n.Access == model.ExplainAccessFullScan {
			item.FullTableScan = true
		}
		if n.EstimatedRows != nil {
			if !hasRows || *n.EstimatedRows > maxRows {
				maxRows = *n.EstimatedRows
				hasRows = true
			}
		}
	}
	for _, r := range risks {
		if r.Code == model.ExplainRiskFullTableScan {
			item.FullTableScan = true
		}
	}
	if hasRows {
		v := maxRows
		item.EstimatedRows = &v
	}

	var findings []sqllint.Finding
	if highRowsEnabled && hasRows && (maxRows >= highThreshU64 || (item.FullTableScan && maxRows >= fullScanHighThresh)) {
		findings = append(findings, sqllint.Finding{
			RuleCode:       sqllint.RuleLiveImpactHighRows,
			Severity:       sqllint.SeverityHigh,
			Category:       sqllint.CategoryPerformance,
			StatementIndex: cand.StatementIndex,
			Message:        fmt.Sprintf("Read-only EXPLAIN estimates %d rows (fullTableScan=%v)", maxRows, item.FullTableScan),
			Suggestion:     "Add or refine an indexed WHERE predicate or execute in bounded chunks.",
		})
	} else if hasRows && maxRows >= batchRowsThresh && (cand.Kind == "update" || cand.Kind == "delete") {
		findings = append(findings, sqllint.Finding{
			RuleCode:       sqllint.RuleDMLUnboundedBatch,
			Severity:       sqllint.SeverityMedium,
			Category:       sqllint.CategoryPerformance,
			StatementIndex: cand.StatementIndex,
			Message:        fmt.Sprintf("Read-only EXPLAIN estimates %d rows affected by DML statement", maxRows),
			Suggestion:     "Consider batching DML updates/deletes to limit lock duration.",
		})
	}
	return item, findings
}

func classifyLivePrecheckFailure(ctx context.Context, err error) (string, string) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrQueryTimeout) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return model.LiveCheckFailureTimeout, "Target database read-only precheck timed out"
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return model.LiveCheckFailureTimeout, "Target database read-only precheck was cancelled"
	}
	if errors.Is(err, ErrQueryBackendFailure) {
		return model.LiveCheckFailureQueryError, "Target database read-only query failed"
	}
	return model.LiveCheckFailureConnectError, "Target database connection or read-only metadata lookup failed"
}
