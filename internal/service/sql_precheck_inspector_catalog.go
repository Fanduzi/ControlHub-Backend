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

// fetchMySQLTableMetadata executes strictly parameterized read-only catalog
// SELECT queries inside ReadOnly:true + Rollback(). Never calls tx.Exec.
func (s *SQLPrecheckInspector) fetchMySQLTableMetadata(
	ctx context.Context,
	dsn, defaultDB string,
	refs []sqllint.TableRef,
) ([]model.TableImpactSummary, error) {
	db, release, err := s.openMySQLReadDB(dsn)
	if err != nil {
		return nil, err
	}
	defer release()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	out := make([]model.TableImpactSummary, 0, len(refs))
	for _, ref := range refs {
		schema := ref.Schema
		if schema == "" {
			schema = defaultDB
		}
		sum := model.TableImpactSummary{
			Schema:    schema,
			TableName: ref.Table,
		}
		if schema == "" {
			out = append(out, sum)
			continue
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
			return nil, rowErr
		}
		sum.Schema = tblSchema
		sum.TableName = tblName
		sum.Exists = true
		sum.Engine = engine
		sum.EstimatedRows = max(estRows, 0)
		sum.DataBytes = max(dataLen, 0)
		sum.IndexBytes = max(idxLen, 0)

		idxRows, idxErr := tx.QueryContext(ctx, `
			SELECT INDEX_NAME, NON_UNIQUE, COLUMN_NAME
			FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
			ORDER BY INDEX_NAME ASC, SEQ_IN_INDEX ASC
			LIMIT 256
		`, tblSchema, tblName)
		if idxErr != nil {
			return nil, idxErr
		}
		byIdx := make(map[string]*model.TableIndexSummary)
		order := make([]string, 0)
		for idxRows.Next() {
			var idxName, colName string
			var nonUnique int
			if scanErr := idxRows.Scan(&idxName, &nonUnique, &colName); scanErr != nil {
				_ = idxRows.Close()
				return nil, scanErr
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
			if colName != "" {
				entry.Columns = append(entry.Columns, colName)
			}
		}
		if rErr := idxRows.Err(); rErr != nil {
			_ = idxRows.Close()
			return nil, rErr
		}
		_ = idxRows.Close()
		for _, name := range order {
			sum.Indexes = append(sum.Indexes, *byIdx[name])
		}
		sum.IndexCount = len(sum.Indexes)
		out = append(out, sum)
	}
	return out, nil
}

// fetchPGTableMetadata executes strictly parameterized read-only pg_catalog
// lookups inside pgx.ReadOnly + Rollback() with pinned search_path and timeout.
func (s *SQLPrecheckInspector) fetchPGTableMetadata(
	ctx context.Context,
	cfg *pgx.ConnConfig,
	pinnedSchema string,
	refs []sqllint.TableRef,
) ([]model.TableImpactSummary, error) {
	if cfg == nil {
		return nil, ErrQueryBackendFailure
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
		return nil, err
	}
	defer release()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), pgExecCleanupWindow)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()

	if _, err := tx.Exec(ctx, `SELECT pg_catalog.set_config('search_path', $1, true)`, pgQuoteIdent(pinnedSchema)+",pg_catalog"); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_catalog.set_config('TimeZone', 'UTC', true)`); err != nil {
		return nil, err
	}
	if err := armExplainStatementTimeout(ctx, tx); err != nil {
		return nil, err
	}

	out := make([]model.TableImpactSummary, 0, len(refs))
	for _, ref := range refs {
		schema := ref.Schema
		if schema == "" {
			schema = pinnedSchema
		}
		sum := model.TableImpactSummary{
			Schema:    schema,
			TableName: ref.Table,
		}
		if slices.Contains(pgExcludedSchemas(), strings.ToLower(schema)) || strings.HasPrefix(strings.ToLower(schema), "pg_") {
			out = append(out, sum)
			continue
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
			return nil, rowErr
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
			return nil, idxErr
		}
		for idxRows.Next() {
			var idxName string
			var isUnique, isPrimary bool
			if scanErr := idxRows.Scan(&idxName, &isUnique, &isPrimary); scanErr != nil {
				idxRows.Close()
				return nil, scanErr
			}
			sum.Indexes = append(sum.Indexes, model.TableIndexSummary{
				Name:    idxName,
				Unique:  isUnique,
				Primary: isPrimary,
			})
		}
		if rErr := idxRows.Err(); rErr != nil {
			idxRows.Close()
			return nil, rErr
		}
		idxRows.Close()
		sum.IndexCount = len(sum.Indexes)
		out = append(out, sum)
	}
	return out, nil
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

func evaluateTierAFindings(lintRes sqllint.Result, tables []model.TableImpactSummary) []sqllint.Finding {
	var findings []sqllint.Finding
	hasMutating := false
	for _, st := range lintRes.Statements {
		if st.Kind == sqllint.StatementKindDDL || st.Kind == sqllint.StatementKindDML {
			hasMutating = true
			break
		}
	}
	for _, tbl := range tables {
		if !tbl.Exists {
			findings = append(findings, sqllint.Finding{
				RuleCode:       sqllint.RuleLiveTargetTableMissing,
				Severity:       sqllint.SeverityMedium,
				Category:       sqllint.CategorySchema,
				StatementIndex: 0,
				Message:        fmt.Sprintf("Referenced base table %q was not found in target catalog", tbl.TableName),
				Suggestion:     "Verify target database/schema selection and table name spelling.",
			})
			continue
		}
		if hasMutating && tbl.EstimatedRows >= precheckHighRowsThresh {
			findings = append(findings, sqllint.Finding{
				RuleCode:       sqllint.RuleLiveImpactHighRows,
				Severity:       sqllint.SeverityHigh,
				Category:       sqllint.CategoryPerformance,
				StatementIndex: 0,
				Message:        fmt.Sprintf("Target table %q has approximately %d estimated rows; DDL/DML impact is high", tbl.TableName, tbl.EstimatedRows),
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
) (model.StatementExplainImpact, []sqllint.Finding) {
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
	if hasRows && (maxRows >= precheckHighRowsThresh || (item.FullTableScan && maxRows >= precheckMedRowsThresh)) {
		findings = append(findings, sqllint.Finding{
			RuleCode:       sqllint.RuleLiveImpactHighRows,
			Severity:       sqllint.SeverityHigh,
			Category:       sqllint.CategoryPerformance,
			StatementIndex: cand.StatementIndex,
			Message:        fmt.Sprintf("Read-only EXPLAIN estimates %d rows (fullTableScan=%v)", maxRows, item.FullTableScan),
			Suggestion:     "Add or refine an indexed WHERE predicate or execute in bounded chunks.",
		})
	} else if hasRows && maxRows >= precheckMedRowsThresh && (cand.Kind == "update" || cand.Kind == "delete") {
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
