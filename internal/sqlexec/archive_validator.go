package sqlexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

// ArchiveValidateInput carries all caller & credential parameters for archive
// AST validation, table safety inspection, and live EXPLAIN analysis.
type ArchiveValidateInput struct {
	ResourceID            uint64
	Engine                string
	RawDSN                string
	DatabaseName          string
	SchemaName            string
	TableName             string
	WherePredicate        string
	ArchiveAction         string
	ArchiveTargetTable    string
	MaxDMLRowsPerChange   uint32
	CredentialModeAllowed bool
	DatabaseAllowed       bool
	Policy                DSNPolicy
	Pin                   TargetPin
}

// ArchiveValidationResult holds both the public DBArchiveEstimateResponse and
// internal compiled metadata needed to construct an immutable throttled_archive step.
type ArchiveValidationResult struct {
	Estimate      model.DBArchiveEstimateResponse
	SourceMeta    TableSafetyMetadata
	TargetMeta    *TableSafetyMetadata
	RenderedWhere string
	CopyColumns   []string
}

type triBool int

const (
	triUnknown triBool = iota
	triTrue
	triFalse
)

type whereASTResult struct {
	renderedWhere string
	refCols       []string
	rejectCode    string // "", empty_where, tautology_where, unsafe_sql_syntax
}

// ValidateAndEstimateArchive executes closed-grammar AST tautology/safety
// validation, live read-only source/target table inspection, and live EXPLAIN
// index verification (strictly rejecting full table scans) without mutating any data.
func ValidateAndEstimateArchive(ctx context.Context, in ArchiveValidateInput) (ArchiveValidationResult, error) {
	eng := strings.ToLower(strings.TrimSpace(in.Engine))
	dbName := strings.TrimSpace(in.DatabaseName)
	schemaName := strings.TrimSpace(in.SchemaName)
	if eng == model.DBExecEnginePostgreSQL && schemaName == "" {
		schemaName = "public"
	} else if eng != model.DBExecEnginePostgreSQL {
		schemaName = ""
	}
	tableName := strings.TrimSpace(in.TableName)
	action := strings.ToLower(strings.TrimSpace(in.ArchiveAction))
	targetTable := strings.TrimSpace(in.ArchiveTargetTable)

	res := ArchiveValidationResult{
		Estimate: model.DBArchiveEstimateResponse{
			ResourceID:           in.ResourceID,
			Engine:               eng,
			DatabaseName:         dbName,
			SchemaName:           schemaName,
			TableName:            tableName,
			ArchiveAction:        action,
			ArchiveTargetTable:   targetTable,
			RejectionReasons:     []string{},
			Warnings:             []string{},
			RecommendedBatchSize: 500,
			RecommendedSleepMs:   100,
		},
	}

	addReason := func(code string) {
		if code == "" || slices.Contains(res.Estimate.RejectionReasons, code) {
			return
		}
		res.Estimate.RejectionReasons = append(res.Estimate.RejectionReasons, code)
	}
	addWarning := func(code string) {
		if code == "" || slices.Contains(res.Estimate.Warnings, code) {
			return
		}
		res.Estimate.Warnings = append(res.Estimate.Warnings, code)
	}

	if !in.CredentialModeAllowed {
		addReason(model.ArchiveRejectCredentialModeNotAllowed)
	}
	if !in.DatabaseAllowed {
		addReason(model.ArchiveRejectDatabaseNotAllowed)
	}
	if action == model.ArchiveActionPurge {
		addWarning(model.ArchiveWarnPurgeIrreversible)
	}
	if action == model.ArchiveActionCopyThenDelete {
		if targetTable == "" {
			addReason(model.ArchiveRejectTargetRequired)
		} else if (eng == model.DBExecEnginePostgreSQL && targetTable == tableName) ||
			(eng != model.DBExecEnginePostgreSQL && strings.EqualFold(targetTable, tableName)) {
			addReason(model.ArchiveRejectTargetSameAsSource)
		}
	}

	// 1. AST validation & recursive tautology analysis BEFORE touching live DB.
	astRes := ValidateArchiveWhereAST(eng, dbName, schemaName, tableName, in.WherePredicate)
	if astRes.rejectCode != "" {
		addReason(astRes.rejectCode)
	}
	res.RenderedWhere = astRes.renderedWhere

	// If database is not allowed on this credential, do NOT open a live connection to it.
	if !in.DatabaseAllowed {
		finalizeArchiveEstimate(&res, in.MaxDMLRowsPerChange)
		return res, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, clampDuration(in.Policy.ConnectTimeout, defaultDriverTimeout))
	defer cancel()

	switch eng {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		if err := inspectAndExplainMySQLArchive(probeCtx, in, astRes, &res, addReason, addWarning); err != nil {
			return ArchiveValidationResult{}, err
		}
	case model.DBExecEnginePostgreSQL:
		if err := inspectAndExplainPGArchive(probeCtx, in, schemaName, astRes, &res, addReason, addWarning); err != nil {
			return ArchiveValidationResult{}, err
		}
	default:
		return ArchiveValidationResult{}, ErrUnsupportedEngine
	}

	finalizeArchiveEstimate(&res, in.MaxDMLRowsPerChange)
	return res, nil
}

func finalizeArchiveEstimate(res *ArchiveValidationResult, maxDMLRows uint32) {
	est := &res.Estimate
	if est.EstimatedRows >= model.ArchiveLargeVolumeWarnRows && !slices.Contains(est.Warnings, model.ArchiveWarnLargeEstimatedVolume) {
		est.Warnings = append(est.Warnings, model.ArchiveWarnLargeEstimatedVolume)
	}
	if maxDMLRows > 0 && est.EstimatedRows > uint64(maxDMLRows) && !slices.Contains(est.Warnings, model.ArchiveWarnEstimatedRowsExceedsRunCap) {
		est.Warnings = append(est.Warnings, model.ArchiveWarnEstimatedRowsExceedsRunCap)
	}
	switch {
	case est.EstimatedRows > 100000:
		est.RecommendedBatchSize = 2000
		est.RecommendedSleepMs = 200
	case est.EstimatedRows > 10000:
		est.RecommendedBatchSize = 1000
		est.RecommendedSleepMs = 100
	default:
		est.RecommendedBatchSize = 500
		est.RecommendedSleepMs = 100
	}
	if res.RenderedWhere != "" {
		if est.Engine == model.DBExecEnginePostgreSQL {
			qTbl := quotePGIdent(est.SchemaName) + "." + quotePGIdent(est.TableName)
			est.SuggestedSQL = fmt.Sprintf("DELETE FROM %s WHERE %s", qTbl, res.RenderedWhere)
		} else {
			qTbl := quoteMySQLIdent(est.DatabaseName) + "." + quoteMySQLIdent(est.TableName)
			est.SuggestedSQL = fmt.Sprintf("DELETE FROM %s WHERE %s", qTbl, res.RenderedWhere)
		}
	}
	est.Safe = len(est.RejectionReasons) == 0
}

// ValidateArchiveWhereAST parses a synthetic SELECT 1 FROM <table> WHERE <predicate>
// using the real Vitess (MySQL/TiDB) or pg_query (PostgreSQL) AST parser and
// rejects empty predicates, tautologies/boolean constants, comments, multi-statements,
// subqueries, CTEs, and non-predicate clauses.
func ValidateArchiveWhereAST(engine, databaseName, schemaName, tableName, rawWhere string) whereASTResult {
	trimmed := strings.TrimSpace(rawWhere)
	if trimmed == "" {
		return whereASTResult{rejectCode: model.ArchiveRejectEmptyWhere}
	}
	if len(trimmed) > model.MaxArchiveWherePredicateLen {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	eng := strings.ToLower(strings.TrimSpace(engine))
	if _, err := preValidateSQLText(eng, trimmed); err != nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	// Reject trailing semicolons inside a WHERE predicate fragment directly.
	if strings.Contains(trimmed, ";") {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}

	switch eng {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		return validateMySQLArchiveWhere(databaseName, tableName, trimmed)
	case model.DBExecEnginePostgreSQL:
		if schemaName == "" {
			schemaName = "public"
		}
		return validatePGArchiveWhere(schemaName, tableName, trimmed)
	default:
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
}

func validateMySQLArchiveWhere(databaseName, tableName, predicate string) whereASTResult {
	parser, err := getMySQLParser()
	if err != nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	qTbl := quoteMySQLIdent(databaseName) + "." + quoteMySQLIdent(tableName)
	synthetic := "SELECT 1 FROM " + qTbl + " WHERE " + predicate
	if _, err := preValidateSQLText(model.DBExecEngineMySQL, synthetic); err != nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	stmt, err := parser.Parse(synthetic)
	if err != nil || stmt == nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	sel, ok := stmt.(*sqlparser.Select)
	if !ok || sel == nil || sel.Where == nil || sel.Where.Expr == nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	if sel.With != nil || sel.Having != nil || (sel.GroupBy != nil && len(sel.GroupBy.Exprs) > 0) || len(sel.OrderBy) > 0 || sel.Limit != nil || sel.Lock != sqlparser.NoLock || len(sel.From) != 1 {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	if _, parsedTbl, tErr := extractMySQLSingleTable(sel.From, databaseName); tErr != nil || !strings.EqualFold(parsedTbl, tableName) {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}

	var refCols []string
	rendered, tv, hasConstOnly, rejCode := evalAndRenderMySQLArchiveExpr(sel.Where.Expr, tableName, &refCols)
	if rejCode != "" {
		return whereASTResult{rejectCode: rejCode}
	}
	if tv == triTrue || hasConstOnly || len(refCols) == 0 {
		return whereASTResult{rejectCode: model.ArchiveRejectTautologyWhere}
	}
	return whereASTResult{
		renderedWhere: rendered,
		refCols:       refCols,
	}
}

func evalAndRenderMySQLArchiveExpr(
	expr sqlparser.Expr,
	tableName string,
	refCols *[]string,
) (rendered string, truth triBool, hasConstOnly bool, rejectCode string) {
	if expr == nil {
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}
	switch e := expr.(type) {
	case *sqlparser.AndExpr:
		lSQL, lTV, lConst, lRej := evalAndRenderMySQLArchiveExpr(e.Left, tableName, refCols)
		if lRej != "" {
			return "", triUnknown, false, lRej
		}
		rSQL, rTV, rConst, rRej := evalAndRenderMySQLArchiveExpr(e.Right, tableName, refCols)
		if rRej != "" {
			return "", triUnknown, false, rRej
		}
		tv := triUnknown
		if lTV == triFalse || rTV == triFalse {
			tv = triFalse
		} else if lTV == triTrue && rTV == triTrue {
			tv = triTrue
		}
		if lConst || rConst || lTV == triTrue || rTV == triTrue {
			return "", tv, true, model.ArchiveRejectTautologyWhere
		}
		return "(" + lSQL + " AND " + rSQL + ")", tv, false, ""

	case *sqlparser.OrExpr:
		lSQL, lTV, lConst, lRej := evalAndRenderMySQLArchiveExpr(e.Left, tableName, refCols)
		if lRej != "" {
			return "", triUnknown, false, lRej
		}
		rSQL, rTV, rConst, rRej := evalAndRenderMySQLArchiveExpr(e.Right, tableName, refCols)
		if rRej != "" {
			return "", triUnknown, false, rRej
		}
		// Detect complementary IS NULL OR IS NOT NULL on the same column.
		if isComplementaryMySQLNullOr(e.Left, e.Right, tableName) {
			return "", triTrue, true, model.ArchiveRejectTautologyWhere
		}
		tv := triUnknown
		if lTV == triTrue || rTV == triTrue {
			tv = triTrue
		} else if lTV == triFalse && rTV == triFalse {
			tv = triFalse
		}
		if tv == triTrue || lConst || rConst {
			return "", tv, true, model.ArchiveRejectTautologyWhere
		}
		return "(" + lSQL + " OR " + rSQL + ")", tv, false, ""

	case *sqlparser.NotExpr:
		innerSQL, innerTV, innerConst, innerRej := evalAndRenderMySQLArchiveExpr(e.Expr, tableName, refCols)
		if innerRej != "" {
			return "", triUnknown, false, innerRej
		}
		tv := triUnknown
		switch innerTV {
		case triTrue:
			tv = triFalse
		case triFalse:
			tv = triTrue
		}
		if tv == triTrue || innerConst {
			return "", tv, true, model.ArchiveRejectTautologyWhere
		}
		return "(NOT (" + innerSQL + "))", tv, false, ""

	case sqlparser.BoolVal:
		if e {
			return "TRUE", triTrue, true, model.ArchiveRejectTautologyWhere
		}
		return "FALSE", triFalse, true, ""

	case *sqlparser.Literal:
		// Bare literal in boolean context (e.g. WHERE 1, OR 1, NOT 0)
		if e.Type == sqlparser.IntVal || e.Type == sqlparser.DecimalVal || e.Type == sqlparser.FloatVal {
			if f, err := strconv.ParseFloat(e.Val, 64); err == nil {
				if f != 0 {
					return e.Val, triTrue, true, model.ArchiveRejectTautologyWhere
				}
				return e.Val, triFalse, true, ""
			}
		}
		return "", triTrue, true, model.ArchiveRejectTautologyWhere

	case *sqlparser.ComparisonExpr:
		return evalMySQLArchiveComparison(e, tableName, refCols)

	case *sqlparser.BetweenExpr:
		lCol, lIsCol := e.Left.(*sqlparser.ColName)
		if !lIsCol {
			// Constant-only BETWEEN (e.g. 1 BETWEEN 0 AND 2)
			if _, e1 := renderMySQLConstExpr(e.Left); e1 == nil {
				if _, e2 := renderMySQLConstExpr(e.From); e2 == nil {
					if _, e3 := renderMySQLConstExpr(e.To); e3 == nil {
						return "", triTrue, true, model.ArchiveRejectTautologyWhere
					}
				}
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		colName, cErr := extractMySQLColumnName(lCol, tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		fromSQL, e1 := renderMySQLConstExpr(e.From)
		toSQL, e2 := renderMySQLConstExpr(e.To)
		if e1 != nil || e2 != nil || fromSQL == "NULL" || toSQL == "NULL" {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		*refCols = append(*refCols, colName)
		if e.IsBetween {
			return fmt.Sprintf("%s BETWEEN %s AND %s", quoteMySQLIdent(colName), fromSQL, toSQL), triUnknown, false, ""
		}
		return fmt.Sprintf("%s NOT BETWEEN %s AND %s", quoteMySQLIdent(colName), fromSQL, toSQL), triUnknown, false, ""

	case *sqlparser.IsExpr:
		col, ok := e.Left.(*sqlparser.ColName)
		if !ok {
			// Constant IS [NOT] NULL / TRUE / FALSE -> tautology/constant
			if _, cErr := renderMySQLConstExpr(e.Left); cErr == nil {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		colName, cErr := extractMySQLColumnName(col, tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		*refCols = append(*refCols, colName)
		switch e.Right {
		case sqlparser.IsNullOp:
			return quoteMySQLIdent(colName) + " IS NULL", triUnknown, false, ""
		case sqlparser.IsNotNullOp:
			return quoteMySQLIdent(colName) + " IS NOT NULL", triUnknown, false, ""
		case sqlparser.IsTrueOp:
			return quoteMySQLIdent(colName) + " IS TRUE", triUnknown, false, ""
		case sqlparser.IsFalseOp:
			return quoteMySQLIdent(colName) + " IS FALSE", triUnknown, false, ""
		default:
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}

	default:
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}
}

func isComplementaryMySQLNullOr(left, right sqlparser.Expr, tableName string) bool {
	li, lok := left.(*sqlparser.IsExpr)
	ri, rok := right.(*sqlparser.IsExpr)
	if !lok || !rok {
		return false
	}
	lc, lco := li.Left.(*sqlparser.ColName)
	rc, rco := ri.Left.(*sqlparser.ColName)
	if !lco || !rco {
		return false
	}
	ln, e1 := extractMySQLColumnName(lc, tableName)
	rn, e2 := extractMySQLColumnName(rc, tableName)
	if e1 != nil || e2 != nil || !strings.EqualFold(ln, rn) {
		return false
	}
	return (li.Right == sqlparser.IsNullOp && ri.Right == sqlparser.IsNotNullOp) ||
		(li.Right == sqlparser.IsNotNullOp && ri.Right == sqlparser.IsNullOp)
}

func evalMySQLArchiveComparison(
	e *sqlparser.ComparisonExpr,
	tableName string,
	refCols *[]string,
) (string, triBool, bool, string) {
	if e.Escape != nil {
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}
	if e.Operator == sqlparser.InOp || e.Operator == sqlparser.NotInOp {
		col, ok := e.Left.(*sqlparser.ColName)
		if !ok {
			if _, cErr := renderMySQLConstExpr(e.Left); cErr == nil {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		colName, cErr := extractMySQLColumnName(col, tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		tuple, ok := e.Right.(sqlparser.ValTuple)
		if !ok || len(tuple) == 0 {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		vals := make([]string, len(tuple))
		for i, item := range tuple {
			lit, lErr := renderMySQLConstExpr(item)
			if lErr != nil || lit == "NULL" {
				return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
			}
			vals[i] = lit
		}
		*refCols = append(*refCols, colName)
		opStr := "IN"
		if e.Operator == sqlparser.NotInOp {
			opStr = "NOT IN"
		}
		return fmt.Sprintf("%s %s (%s)", quoteMySQLIdent(colName), opStr, strings.Join(vals, ", ")), triUnknown, false, ""
	}

	var opStr, flippedOp string
	switch e.Operator {
	case sqlparser.EqualOp:
		opStr, flippedOp = "=", "="
	case sqlparser.NullSafeEqualOp:
		opStr, flippedOp = "<=>", "<=>"
	case sqlparser.NotEqualOp:
		opStr, flippedOp = "<>", "<>"
	case sqlparser.LessThanOp:
		opStr, flippedOp = "<", ">"
	case sqlparser.LessEqualOp:
		opStr, flippedOp = "<=", ">="
	case sqlparser.GreaterThanOp:
		opStr, flippedOp = ">", "<"
	case sqlparser.GreaterEqualOp:
		opStr, flippedOp = ">=", "<="
	default:
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}

	lCol, lIsCol := e.Left.(*sqlparser.ColName)
	rCol, rIsCol := e.Right.(*sqlparser.ColName)

	// Column-vs-column comparison: reflexive tautology (col = col, col <= col, col >= col, col <=> col)
	if lIsCol && rIsCol {
		ln, e1 := extractMySQLColumnName(lCol, tableName)
		rn, e2 := extractMySQLColumnName(rCol, tableName)
		if e1 != nil || e2 != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		if strings.EqualFold(ln, rn) {
			return "", triTrue, true, model.ArchiveRejectTautologyWhere
		}
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}

	// Constant-vs-constant comparison (e.g., 1=1, 'a'='a', 0<1, 1<>2, NOT(1=2))
	if !lIsCol && !rIsCol {
		if tv, ok := evalConstComparisonMySQL(e.Left, e.Right, opStr); ok {
			if tv == triTrue {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "", triFalse, true, ""
		}
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}

	if opStr == "<=>" {
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}

	var colName string
	var constExpr sqlparser.Expr
	if lIsCol {
		var cErr error
		colName, cErr = extractMySQLColumnName(lCol, tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		constExpr = e.Right
	} else {
		var cErr error
		colName, cErr = extractMySQLColumnName(rCol, tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		constExpr = e.Left
		opStr = flippedOp
	}

	lit, lErr := renderMySQLConstExpr(constExpr)
	if lErr != nil || lit == "NULL" {
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}
	*refCols = append(*refCols, colName)
	return fmt.Sprintf("%s %s %s", quoteMySQLIdent(colName), opStr, lit), triUnknown, false, ""
}

func evalConstComparisonMySQL(left, right sqlparser.Expr, op string) (triBool, bool) {
	lStr, e1 := renderMySQLConstExpr(left)
	rStr, e2 := renderMySQLConstExpr(right)
	if e1 != nil || e2 != nil {
		return triUnknown, false
	}
	return evalRenderedConstComparison(lStr, rStr, op), true
}

func evalRenderedConstComparison(lStr, rStr, op string) triBool {
	if lStr == "NULL" || rStr == "NULL" {
		if op == "<=>" {
			if lStr == "NULL" && rStr == "NULL" {
				return triTrue
			}
			return triFalse
		}
		return triFalse
	}
	// Try numeric comparison first.
	lf, lNumErr := new(big.Rat).SetString(lStr)
	rf, rNumErr := new(big.Rat).SetString(rStr)
	var cmp int
	if lNumErr && rNumErr {
		cmp = lf.Cmp(rf)
	} else {
		cmp = strings.Compare(lStr, rStr)
	}
	switch op {
	case "=", "<=>":
		if cmp == 0 {
			return triTrue
		}
		return triFalse
	case "<>", "!=":
		if cmp != 0 {
			return triTrue
		}
		return triFalse
	case "<":
		if cmp < 0 {
			return triTrue
		}
		return triFalse
	case "<=":
		if cmp <= 0 {
			return triTrue
		}
		return triFalse
	case ">":
		if cmp > 0 {
			return triTrue
		}
		return triFalse
	case ">=":
		if cmp >= 0 {
			return triTrue
		}
		return triFalse
	default:
		return triUnknown
	}
}

func validatePGArchiveWhere(schemaName, tableName, predicate string) whereASTResult {
	if err := pgsql.EnsureInitialized(); err != nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	qTbl := quotePGIdent(schemaName) + "." + quotePGIdent(tableName)
	synthetic := "SELECT 1 FROM " + qTbl + " WHERE " + predicate
	if _, err := preValidateSQLText(model.DBExecEnginePostgreSQL, synthetic); err != nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	tree, err := pgquery.Parse(synthetic)
	if err != nil || tree == nil || len(tree.Stmts) != 1 || tree.Stmts[0].GetStmt() == nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	sel := tree.Stmts[0].GetStmt().GetSelectStmt()
	if sel == nil || sel.GetWhereClause() == nil {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	if sel.GetWithClause() != nil || sel.GetOp() != pg.SetOperation_SETOP_NONE ||
		len(sel.GetGroupClause()) > 0 || sel.GetHavingClause() != nil ||
		len(sel.GetSortClause()) > 0 || sel.GetLimitCount() != nil || sel.GetLimitOffset() != nil ||
		len(sel.GetLockingClause()) > 0 || len(sel.GetFromClause()) != 1 {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}
	rv := sel.GetFromClause()[0].GetRangeVar()
	if rv == nil || rv.GetRelname() != tableName || (rv.GetSchemaname() != "" && rv.GetSchemaname() != schemaName) {
		return whereASTResult{rejectCode: model.ArchiveRejectUnsafeSQLSyntax}
	}

	var refCols []string
	rendered, tv, hasConstOnly, rejCode := evalAndRenderPGArchiveExpr(sel.GetWhereClause(), tableName, &refCols)
	if rejCode != "" {
		return whereASTResult{rejectCode: rejCode}
	}
	if tv == triTrue || hasConstOnly || len(refCols) == 0 {
		return whereASTResult{rejectCode: model.ArchiveRejectTautologyWhere}
	}
	return whereASTResult{
		renderedWhere: rendered,
		refCols:       refCols,
	}
}

func evalAndRenderPGArchiveExpr(
	node *pg.Node,
	tableName string,
	refCols *[]string,
) (rendered string, truth triBool, hasConstOnly bool, rejectCode string) {
	if node == nil {
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}
	switch n := node.Node.(type) {
	case *pg.Node_BoolExpr:
		be := n.BoolExpr
		switch be.GetBoolop() {
		case pg.BoolExprType_AND_EXPR:
			parts := make([]string, 0, len(be.GetArgs()))
			tv := triTrue
			anyConst := false
			for _, arg := range be.GetArgs() {
				pSQL, pTV, pConst, pRej := evalAndRenderPGArchiveExpr(arg, tableName, refCols)
				if pRej != "" {
					return "", triUnknown, false, pRej
				}
				if pTV == triFalse {
					tv = triFalse
				} else if pTV == triUnknown && tv == triTrue {
					tv = triUnknown
				}
				if pConst || pTV == triTrue {
					anyConst = true
				}
				parts = append(parts, pSQL)
			}
			if anyConst || tv == triTrue {
				return "", tv, true, model.ArchiveRejectTautologyWhere
			}
			return "(" + strings.Join(parts, " AND ") + ")", tv, false, ""

		case pg.BoolExprType_OR_EXPR:
			parts := make([]string, 0, len(be.GetArgs()))
			tv := triFalse
			anyConst := false
			for _, arg := range be.GetArgs() {
				pSQL, pTV, pConst, pRej := evalAndRenderPGArchiveExpr(arg, tableName, refCols)
				if pRej != "" {
					return "", triUnknown, false, pRej
				}
				if pTV == triTrue {
					tv = triTrue
				} else if pTV == triUnknown && tv == triFalse {
					tv = triUnknown
				}
				if pConst {
					anyConst = true
				}
				parts = append(parts, pSQL)
			}
			if isComplementaryPGNullOr(be.GetArgs(), tableName) {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			if tv == triTrue || anyConst {
				return "", tv, true, model.ArchiveRejectTautologyWhere
			}
			return "(" + strings.Join(parts, " OR ") + ")", tv, false, ""

		case pg.BoolExprType_NOT_EXPR:
			if len(be.GetArgs()) != 1 {
				return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
			}
			innerSQL, innerTV, innerConst, innerRej := evalAndRenderPGArchiveExpr(be.GetArgs()[0], tableName, refCols)
			if innerRej != "" {
				return "", triUnknown, false, innerRej
			}
			tv := triUnknown
			switch innerTV {
			case triTrue:
				tv = triFalse
			case triFalse:
				tv = triTrue
			}
			if tv == triTrue || innerConst {
				return "", tv, true, model.ArchiveRejectTautologyWhere
			}
			return "(NOT (" + innerSQL + "))", tv, false, ""
		}

	case *pg.Node_AConst:
		ac := n.AConst
		if bv, ok := ac.Val.(*pg.A_Const_Boolval); ok {
			if bv.Boolval.GetBoolval() {
				return "TRUE", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "FALSE", triFalse, true, ""
		}
		return "", triTrue, true, model.ArchiveRejectTautologyWhere

	case *pg.Node_TypeCast:
		// Allow constant type casts like 'true'::boolean to be caught as tautology.
		if _, err := renderPGArchiveConstNode(node); err == nil {
			return "", triTrue, true, model.ArchiveRejectTautologyWhere
		}
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax

	case *pg.Node_NullTest:
		nt := n.NullTest
		colName, ok, cErr := extractPGColumnRef(nt.GetArg(), tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		if !ok {
			if _, err := renderPGArchiveConstNode(nt.GetArg()); err == nil {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		*refCols = append(*refCols, colName)
		if nt.GetNulltesttype() == pg.NullTestType_IS_NULL {
			return quotePGIdent(colName) + " IS NULL", triUnknown, false, ""
		}
		return quotePGIdent(colName) + " IS NOT NULL", triUnknown, false, ""

	case *pg.Node_AExpr:
		return evalPGArchiveAExpr(n.AExpr, tableName, refCols)

	default:
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}
	return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
}

func isComplementaryPGNullOr(args []*pg.Node, tableName string) bool {
	nullCols := make(map[string]bool)
	notNullCols := make(map[string]bool)
	for _, a := range args {
		nt := a.GetNullTest()
		if nt == nil {
			continue
		}
		col, ok, err := extractPGColumnRef(nt.GetArg(), tableName)
		if err != nil || !ok {
			continue
		}
		if nt.GetNulltesttype() == pg.NullTestType_IS_NULL {
			nullCols[col] = true
		} else {
			notNullCols[col] = true
		}
	}
	for col := range nullCols {
		if notNullCols[col] {
			return true
		}
	}
	return false
}

func evalPGArchiveAExpr(ae *pg.A_Expr, tableName string, refCols *[]string) (string, triBool, bool, string) {
	switch ae.GetKind() {
	case pg.A_Expr_Kind_AEXPR_IN:
		colName, ok, cErr := extractPGColumnRef(ae.GetLexpr(), tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		if !ok {
			if _, err := renderPGArchiveConstNode(ae.GetLexpr()); err == nil {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		list := ae.GetRexpr().GetList()
		if list == nil || len(list.GetItems()) == 0 {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		opName := extractPGExprOpName(ae.GetName())
		isNotIn := opName == "<>"
		if opName != "=" && !isNotIn {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		vals := make([]string, len(list.GetItems()))
		for i, item := range list.GetItems() {
			lit, lErr := renderPGArchiveConstNode(item)
			if lErr != nil || lit == "NULL" {
				return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
			}
			vals[i] = lit
		}
		*refCols = append(*refCols, colName)
		opStr := "IN"
		if isNotIn {
			opStr = "NOT IN"
		}
		return fmt.Sprintf("%s %s (%s)", quotePGIdent(colName), opStr, strings.Join(vals, ", ")), triUnknown, false, ""

	case pg.A_Expr_Kind_AEXPR_BETWEEN, pg.A_Expr_Kind_AEXPR_NOT_BETWEEN:
		colName, ok, cErr := extractPGColumnRef(ae.GetLexpr(), tableName)
		if cErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		if !ok {
			if _, err := renderPGArchiveConstNode(ae.GetLexpr()); err == nil {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		list := ae.GetRexpr().GetList()
		if list == nil || len(list.GetItems()) != 2 {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		fromSQL, e1 := renderPGArchiveConstNode(list.GetItems()[0])
		toSQL, e2 := renderPGArchiveConstNode(list.GetItems()[1])
		if e1 != nil || e2 != nil || fromSQL == "NULL" || toSQL == "NULL" {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		*refCols = append(*refCols, colName)
		if ae.GetKind() == pg.A_Expr_Kind_AEXPR_BETWEEN {
			return fmt.Sprintf("%s BETWEEN %s AND %s", quotePGIdent(colName), fromSQL, toSQL), triUnknown, false, ""
		}
		return fmt.Sprintf("%s NOT BETWEEN %s AND %s", quotePGIdent(colName), fromSQL, toSQL), triUnknown, false, ""

	case pg.A_Expr_Kind_AEXPR_OP:
		opName := extractPGExprOpName(ae.GetName())
		var opStr, flippedOp string
		switch opName {
		case "=":
			opStr, flippedOp = "=", "="
		case "<>", "!=":
			opStr, flippedOp = "<>", "<>"
		case "<":
			opStr, flippedOp = "<", ">"
		case "<=":
			opStr, flippedOp = "<=", ">="
		case ">":
			opStr, flippedOp = ">", "<"
		case ">=":
			opStr, flippedOp = ">=", "<="
		default:
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		lCol, lIsCol, lErr := extractPGColumnRef(ae.GetLexpr(), tableName)
		if lErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		rCol, rIsCol, rErr := extractPGColumnRef(ae.GetRexpr(), tableName)
		if rErr != nil {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		if lIsCol && rIsCol {
			if lCol == rCol {
				return "", triTrue, true, model.ArchiveRejectTautologyWhere
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		if !lIsCol && !rIsCol {
			lStr, e1 := renderPGArchiveConstNode(ae.GetLexpr())
			rStr, e2 := renderPGArchiveConstNode(ae.GetRexpr())
			if e1 == nil && e2 == nil {
				tv := evalRenderedConstComparison(lStr, rStr, opStr)
				if tv == triTrue {
					return "", triTrue, true, model.ArchiveRejectTautologyWhere
				}
				return "", triFalse, true, ""
			}
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		var colName string
		var constNode *pg.Node
		if lIsCol {
			colName = lCol
			constNode = ae.GetRexpr()
		} else {
			colName = rCol
			constNode = ae.GetLexpr()
			opStr = flippedOp
		}
		lit, err := renderPGArchiveConstNode(constNode)
		if err != nil || lit == "NULL" {
			return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
		}
		*refCols = append(*refCols, colName)
		return fmt.Sprintf("%s %s %s", quotePGIdent(colName), opStr, lit), triUnknown, false, ""

	default:
		return "", triUnknown, false, model.ArchiveRejectUnsafeSQLSyntax
	}
}

func renderPGArchiveConstNode(node *pg.Node) (string, error) {
	if s, err := renderPGConstNode(node); err == nil {
		return s, nil
	}
	if tc := node.GetTypeCast(); tc != nil {
		inner, err := renderPGConstNode(tc.GetArg())
		if err != nil {
			return "", err
		}
		if tn := tc.GetTypeName(); tn != nil && len(tn.GetNames()) > 0 {
			last := tn.GetNames()[len(tn.GetNames())-1].GetString_()
			if last != nil {
				switch strings.ToLower(last.GetSval()) {
				case "timestamp", "timestamptz", "date", "int2", "int4", "int8", "numeric", "text", "varchar", "bool", "uuid":
					return inner + "::" + strings.ToLower(last.GetSval()), nil
				}
			}
		}
	}
	return "", fmt.Errorf("non-constant PG node")
}

func inspectAndExplainMySQLArchive(
	ctx context.Context,
	in ArchiveValidateInput,
	astRes whereASTResult,
	res *ArchiveValidationResult,
	addReason func(string),
	addWarning func(string),
) error {
	db, err := openDedicatedMySQLDB(ctx, in.RawDSN, in.DatabaseName, in.Policy, &in.Pin, defaultDriverTimeout)
	if err != nil {
		return err
	}
	defer db.Close()

	meta, err := inspectMySQLTableSafetyOn(ctx, db, in.Engine, in.DatabaseName, in.TableName)
	if err != nil {
		return err
	}
	res.SourceMeta = meta
	if !meta.Exists || !meta.IsBaseTable || !strings.EqualFold(meta.StorageEngine, "InnoDB") {
		addReason(model.ArchiveRejectTableNotFound)
	} else {
		res.Estimate.TableName = meta.TableName
		if len(meta.PrimaryKeyColumns) != 1 || (meta.PrimaryKeyDataType != "int64" && meta.PrimaryKeyDataType != "uint64") {
			addReason(model.ArchiveRejectMissingSinglePK)
		} else {
			res.Estimate.PKColumn = meta.PrimaryKeyColumns[0]
			res.Estimate.PKType = meta.PrimaryKeySQLType
			if res.Estimate.PKType == "" {
				res.Estimate.PKType = meta.PrimaryKeyDataType
			}
		}
		if meta.TriggerCount > 0 {
			addReason(model.ArchiveRejectTriggersPresent)
		}
		if meta.InboundFKCount > 0 || meta.CascadeChildFKCount > 0 {
			addReason(model.ArchiveRejectForeignKeyChildrenPresent)
		}
		if !meta.HasReplica {
			addWarning(model.ArchiveWarnReplicaLagNotConfigured)
		}
		if astRes.rejectCode == "" {
			if err := validateTargetColumns(meta, nil, astRes.refCols, res.Estimate.PKColumn, true); err != nil {
				addReason(model.ArchiveRejectUnsafeSQLSyntax)
			}
		}
	}

	if in.ArchiveAction == model.ArchiveActionCopyThenDelete && in.ArchiveTargetTable != "" && !strings.EqualFold(in.ArchiveTargetTable, in.TableName) {
		targetMeta, tErr := inspectMySQLTableSafetyOn(ctx, db, in.Engine, in.DatabaseName, in.ArchiveTargetTable)
		if tErr != nil {
			return tErr
		}
		res.TargetMeta = &targetMeta
		if !targetMeta.Exists || !targetMeta.IsBaseTable || !strings.EqualFold(targetMeta.StorageEngine, "InnoDB") {
			addReason(model.ArchiveRejectTargetMissing)
		} else if meta.Exists && meta.IsBaseTable {
			res.Estimate.ArchiveTargetTable = targetMeta.TableName
			copyCols, compatible := checkArchiveTargetSchemaCompatible(meta, targetMeta, true)
			if !compatible {
				addReason(model.ArchiveRejectTargetSchemaMismatch)
			} else {
				res.CopyColumns = copyCols
			}
		}
	}

	// Run live read-only EXPLAIN when table exists and WHERE AST is valid.
	if meta.Exists && meta.IsBaseTable && astRes.rejectCode == "" && !slices.Contains(res.Estimate.RejectionReasons, model.ArchiveRejectUnsafeSQLSyntax) {
		pkExpr := "1"
		if len(meta.PrimaryKeyColumns) == 1 {
			pkExpr = quoteMySQLIdent(meta.PrimaryKeyColumns[0])
		}
		qTbl := quoteMySQLIdent(in.DatabaseName) + "." + quoteMySQLIdent(meta.TableName)
		explainSQL := fmt.Sprintf("EXPLAIN SELECT %s FROM %s WHERE %s", pkExpr, qTbl, astRes.renderedWhere)
		ident := ParseServerIdentity(in.Engine, meta.EngineVersion, meta.VersionComment)
		expRes, expErr := runMySQLExplain(ctx, db, ident.IsTiDB, explainSQL)
		if expErr != nil {
			addReason(model.ArchiveRejectUnsafeSQLSyntax)
		} else {
			res.Estimate.EstimatedRows = expRes.estimatedRows
			res.Estimate.IndexUsed = expRes.indexUsed
			res.Estimate.AccessType = expRes.accessType
			res.Estimate.FullTableScan = expRes.fullTableScan
			if expRes.fullTableScan {
				addReason(model.ArchiveRejectFullTableScan)
			}
		}
	}
	return nil
}

type archiveExplainSummary struct {
	estimatedRows uint64
	indexUsed     string
	accessType    string
	fullTableScan bool
}

func runMySQLExplain(ctx context.Context, db *sql.DB, isTiDB bool, explainSQL string) (archiveExplainSummary, error) {
	rows, err := db.QueryContext(ctx, explainSQL)
	if err != nil {
		return archiveExplainSummary{}, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return archiveExplainSummary{}, err
	}
	colIdx := make(map[string]int, len(cols))
	for i, c := range cols {
		colIdx[strings.ToLower(strings.TrimSpace(c))] = i
	}

	var out archiveExplainSummary
	rawVals := make([]sql.RawBytes, len(cols))
	scanArgs := make([]any, len(cols))
	for i := range rawVals {
		scanArgs[i] = &rawVals[i]
	}

	rowCount := 0
	for rows.Next() {
		if err := rows.Scan(scanArgs...); err != nil {
			return archiveExplainSummary{}, err
		}
		rowCount++
		getStr := func(name string) string {
			idx, ok := colIdx[name]
			if !ok || rawVals[idx] == nil {
				return ""
			}
			return strings.TrimSpace(string(rawVals[idx]))
		}
		if isTiDB {
			idVal := getStr("id")
			estVal := getStr("estrows")
			accObj := getStr("access object")
			if strings.Contains(idVal, "TableFullScan") {
				out.fullTableScan = true
				out.accessType = "ALL"
			}
			if strings.Contains(idVal, "IndexRangeScan") || strings.Contains(idVal, "TableRangeScan") || strings.Contains(idVal, "Point_Get") || strings.Contains(idVal, "IndexLookUp") {
				if out.accessType == "" {
					out.accessType = "range"
				}
				if out.indexUsed == "" && accObj != "" {
					out.indexUsed = extractTiDBIndexName(accObj)
				}
			}
			if rowCount == 1 && estVal != "" {
				if f, pErr := strconv.ParseFloat(estVal, 64); pErr == nil && f >= 0 {
					out.estimatedRows = uint64(math.Round(f))
				}
			}
			continue
		}

		// Standard MySQL EXPLAIN row.
		typ := getStr("type")
		key := getStr("key")
		rowsStr := getStr("rows")
		extra := getStr("extra")
		if strings.Contains(strings.ToLower(extra), "impossible where") || strings.Contains(strings.ToLower(extra), "no matching row") {
			out.accessType = "const"
			out.estimatedRows = 0
			out.fullTableScan = false
			continue
		}
		if out.accessType == "" && typ != "" {
			out.accessType = typ
		}
		if out.indexUsed == "" && key != "" {
			out.indexUsed = key
		}
		if rowsStr != "" {
			if n, pErr := strconv.ParseUint(rowsStr, 10, 64); pErr == nil && n > out.estimatedRows {
				out.estimatedRows = n
			}
		}
		if strings.EqualFold(typ, "ALL") {
			out.fullTableScan = true
		}
	}
	if err := rows.Err(); err != nil {
		return archiveExplainSummary{}, err
	}
	if rowCount == 0 {
		return archiveExplainSummary{}, fmt.Errorf("EXPLAIN returned zero rows")
	}
	return out, nil
}

func extractTiDBIndexName(accessObj string) string {
	// e.g. "table:orders, index:idx_orders_created(created_at)"
	idx := strings.Index(accessObj, "index:")
	if idx < 0 {
		return "PRIMARY"
	}
	rest := accessObj[idx+len("index:"):]
	if cut := strings.IndexAny(rest, "(, "); cut > 0 {
		return strings.TrimSpace(rest[:cut])
	}
	return strings.TrimSpace(rest)
}

func inspectAndExplainPGArchive(
	ctx context.Context,
	in ArchiveValidateInput,
	schemaName string,
	astRes whereASTResult,
	res *ArchiveValidationResult,
	addReason func(string),
	addWarning func(string),
) error {
	conn, err := openDedicatedPGConn(ctx, in.RawDSN, in.DatabaseName, in.Policy, &in.Pin, defaultDriverTimeout)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())

	meta, err := inspectPGTableSafetyOn(ctx, conn, in.DatabaseName, schemaName, in.TableName)
	if err != nil {
		return err
	}
	res.SourceMeta = meta
	if !meta.Exists || !meta.IsBaseTable || meta.StorageEngine != "permanent" {
		addReason(model.ArchiveRejectTableNotFound)
	} else {
		res.Estimate.SchemaName = meta.SchemaName
		res.Estimate.TableName = meta.TableName
		if len(meta.PrimaryKeyColumns) != 1 || meta.PrimaryKeyDataType != "int64" {
			addReason(model.ArchiveRejectMissingSinglePK)
		} else {
			res.Estimate.PKColumn = meta.PrimaryKeyColumns[0]
			res.Estimate.PKType = meta.PrimaryKeySQLType
			if res.Estimate.PKType == "" {
				res.Estimate.PKType = "bigint"
			}
		}
		if meta.TriggerCount > 0 {
			addReason(model.ArchiveRejectTriggersPresent)
		}
		if meta.InboundFKCount > 0 || meta.CascadeChildFKCount > 0 {
			addReason(model.ArchiveRejectForeignKeyChildrenPresent)
		}
		if !meta.HasReplica {
			addWarning(model.ArchiveWarnReplicaLagNotConfigured)
		}
		if astRes.rejectCode == "" {
			if err := validateTargetColumns(meta, nil, astRes.refCols, res.Estimate.PKColumn, false); err != nil {
				addReason(model.ArchiveRejectUnsafeSQLSyntax)
			}
		}
	}

	if in.ArchiveAction == model.ArchiveActionCopyThenDelete && in.ArchiveTargetTable != "" && in.ArchiveTargetTable != in.TableName {
		targetMeta, tErr := inspectPGTableSafetyOn(ctx, conn, in.DatabaseName, schemaName, in.ArchiveTargetTable)
		if tErr != nil {
			return tErr
		}
		res.TargetMeta = &targetMeta
		if !targetMeta.Exists || !targetMeta.IsBaseTable || targetMeta.StorageEngine != "permanent" {
			addReason(model.ArchiveRejectTargetMissing)
		} else if meta.Exists && meta.IsBaseTable {
			res.Estimate.ArchiveTargetTable = targetMeta.TableName
			copyCols, compatible := checkArchiveTargetSchemaCompatible(meta, targetMeta, false)
			if !compatible {
				addReason(model.ArchiveRejectTargetSchemaMismatch)
			} else {
				res.CopyColumns = copyCols
			}
		}
	}

	if meta.Exists && meta.IsBaseTable && astRes.rejectCode == "" && !slices.Contains(res.Estimate.RejectionReasons, model.ArchiveRejectUnsafeSQLSyntax) {
		pkExpr := "1"
		if len(meta.PrimaryKeyColumns) == 1 {
			pkExpr = quotePGIdent(meta.PrimaryKeyColumns[0])
		}
		qTbl := quotePGIdent(meta.SchemaName) + "." + quotePGIdent(meta.TableName)
		explainSQL := fmt.Sprintf("EXPLAIN (FORMAT JSON) SELECT %s FROM %s WHERE %s", pkExpr, qTbl, astRes.renderedWhere)
		expRes, expErr := runPGExplain(ctx, conn, explainSQL, meta.TableName)
		if expErr != nil {
			addReason(model.ArchiveRejectUnsafeSQLSyntax)
		} else {
			res.Estimate.EstimatedRows = expRes.estimatedRows
			res.Estimate.IndexUsed = expRes.indexUsed
			res.Estimate.AccessType = expRes.accessType
			res.Estimate.FullTableScan = expRes.fullTableScan
			if expRes.fullTableScan {
				addReason(model.ArchiveRejectFullTableScan)
			}
		}
	}
	return nil
}

func runPGExplain(ctx context.Context, conn *pgx.Conn, explainSQL, tableName string) (archiveExplainSummary, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return archiveExplainSummary{}, err
	}
	defer rollbackPGTx(tx)

	var rawJSON string
	if err := tx.QueryRow(ctx, explainSQL).Scan(&rawJSON); err != nil {
		return archiveExplainSummary{}, err
	}
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &plans); err != nil || len(plans) == 0 || plans[0].Plan == nil {
		return archiveExplainSummary{}, fmt.Errorf("malformed PG EXPLAIN JSON")
	}

	var out archiveExplainSummary
	if rowsF, ok := plans[0].Plan["Plan Rows"].(float64); ok && rowsF >= 0 {
		out.estimatedRows = uint64(math.Round(rowsF))
	}
	walkPGExplainNode(plans[0].Plan, tableName, &out)
	if out.accessType == "" {
		if nt, ok := plans[0].Plan["Node Type"].(string); ok {
			out.accessType = nt
		}
	}
	return out, nil
}

func walkPGExplainNode(node map[string]any, tableName string, out *archiveExplainSummary) {
	if node == nil {
		return
	}
	nodeType, _ := node["Node Type"].(string)
	relName, _ := node["Relation Name"].(string)
	idxName, _ := node["Index Name"].(string)

	if strings.EqualFold(nodeType, "Seq Scan") && (relName == "" || relName == tableName) {
		out.fullTableScan = true
		out.accessType = "Seq Scan"
	} else if idxName != "" && out.indexUsed == "" {
		out.indexUsed = idxName
		if out.accessType == "" {
			out.accessType = nodeType
		}
	} else if strings.EqualFold(nodeType, "Result") && out.accessType == "" {
		// One-Time Filter: false (impossible WHERE) -> 0 rows, not full scan.
		out.accessType = "Result"
	}

	if children, ok := node["Plans"].([]any); ok {
		for _, ch := range children {
			if m, ok := ch.(map[string]any); ok {
				walkPGExplainNode(m, tableName, out)
			}
		}
	}
}

// checkArchiveTargetSchemaCompatible verifies that archiveTargetTable contains
// every non-generated source column with compatible types, has no extra NOT NULL
// columns lacking a default, and has a matching PK column for idempotent copy.
func checkArchiveTargetSchemaCompatible(src, dst TableSafetyMetadata, caseInsensitive bool) ([]string, bool) {
	if len(src.PrimaryKeyColumns) != 1 || len(dst.PrimaryKeyColumns) != 1 {
		return nil, false
	}
	if caseInsensitive {
		if !strings.EqualFold(src.PrimaryKeyColumns[0], dst.PrimaryKeyColumns[0]) {
			return nil, false
		}
	} else if src.PrimaryKeyColumns[0] != dst.PrimaryKeyColumns[0] {
		return nil, false
	}

	srcCols := src.ColumnOrder
	if len(srcCols) == 0 {
		for k := range src.Columns {
			srcCols = append(srcCols, k)
		}
		slices.Sort(srcCols)
	}

	copyCols := make([]string, 0, len(srcCols))
	matchedDstCols := make(map[string]bool, len(srcCols))
	for _, colName := range srcCols {
		sc, ok := src.Columns[colName]
		if !ok || sc.Generated {
			continue
		}
		dc, exists := lookupColumnMeta(dst.Columns, sc.Name, caseInsensitive)
		if !exists || dc.Generated {
			return nil, false
		}
		if !archiveColumnMetaCompatible(sc, dc, caseInsensitive) {
			return nil, false
		}
		copyCols = append(copyCols, sc.Name)
		key := dc.Name
		if caseInsensitive {
			key = strings.ToLower(key)
		}
		matchedDstCols[key] = true
	}
	if len(copyCols) == 0 {
		return nil, false
	}

	for _, dc := range dst.Columns {
		if dc.Generated {
			continue
		}
		key := dc.Name
		if caseInsensitive {
			key = strings.ToLower(key)
		}
		if matchedDstCols[key] {
			continue
		}
		// Extra column in archive target must be nullable or have a default value.
		if !dc.Nullable && !dc.HasDefault {
			return nil, false
		}
	}
	return copyCols, true
}

func archiveColumnMetaCompatible(sc, dc ColumnMeta, isMySQL bool) bool {
	if sc.Nullable && !dc.Nullable {
		return false
	}
	s := normalizeArchiveBaseType(sc.DataType)
	d := normalizeArchiveBaseType(dc.DataType)

	// 1. Integers: preserve sign and range strictly.
	sIntBits := archiveIntBitWidth(s)
	dIntBits := archiveIntBitWidth(d)
	if sIntBits > 0 || dIntBits > 0 {
		if sIntBits == 0 || dIntBits == 0 {
			return false
		}
		if !sc.Unsigned && dc.Unsigned {
			return false
		}
		if sc.Unsigned && !dc.Unsigned {
			return dIntBits > sIntBits
		}
		return dIntBits >= sIntBits
	}

	// 2. Exact decimals: reject float/double coercions and verify both integer digits & scale.
	sIsDec := s == "decimal" || s == "numeric"
	dIsDec := d == "decimal" || d == "numeric"
	if sIsDec || dIsDec {
		if !sIsDec || !dIsDec {
			return false
		}
		if !sc.Unsigned && dc.Unsigned {
			return false
		}
		if sc.NumericPrecision == nil || sc.NumericScale == nil {
			// Unbounded PG numeric requires unbounded destination numeric.
			return dc.NumericPrecision == nil && dc.NumericScale == nil
		}
		if dc.NumericPrecision == nil || dc.NumericScale == nil {
			// Bounded decimal/numeric into unbounded PG numeric is lossless.
			return !isMySQL
		}
		srcPrec, srcScale := *sc.NumericPrecision, *sc.NumericScale
		dstPrec, dstScale := *dc.NumericPrecision, *dc.NumericScale
		return dstScale >= srcScale && (dstPrec-dstScale) >= (srcPrec-srcScale)
	}

	// 3. Binary floating-point types: preserve precision and sign.
	sFloatBits := archiveFloatBitWidth(s)
	dFloatBits := archiveFloatBitWidth(d)
	if sFloatBits > 0 || dFloatBits > 0 {
		if sFloatBits == 0 || dFloatBits == 0 {
			return false
		}
		if !sc.Unsigned && dc.Unsigned {
			return false
		}
		return dFloatBits >= sFloatBits
	}

	// 4. Character string types: enforce length, padding semantics, and charset width.
	sIsStr := isArchiveStringType(s)
	dIsStr := isArchiveStringType(d)
	if sIsStr || dIsStr {
		if !sIsStr || !dIsStr {
			return false
		}
		// Reject copying variable-length strings into fixed-width CHAR/BPCHAR
		// (padding or trailing-space stripping can alter stored values).
		if (d == "char" || d == "bpchar") && (s != "char" && s != "bpchar") {
			return false
		}
		if isMySQL && !archiveMySQLCharsetCompatible(sc.CharacterSetName, dc.CharacterSetName) {
			return false
		}
		sLen, sUnbounded, sOK := archiveStringMaxLength(sc, s, isMySQL)
		dLen, dUnbounded, dOK := archiveStringMaxLength(dc, d, isMySQL)
		if !sOK || !dOK {
			return false
		}
		if sUnbounded {
			return dUnbounded
		}
		if dUnbounded {
			return true
		}
		return dLen >= sLen
	}

	// 5. Binary / BLOB types: enforce byte length and reject varbinary/blob -> fixed binary.
	sIsBin := isArchiveBinaryType(s)
	dIsBin := isArchiveBinaryType(d)
	if sIsBin || dIsBin {
		if !sIsBin || !dIsBin {
			return false
		}
		if d == "binary" && s != "binary" {
			return false
		}
		sLen, sUnbounded, sOK := archiveBinaryMaxLength(sc, s, isMySQL)
		dLen, dUnbounded, dOK := archiveBinaryMaxLength(dc, d, isMySQL)
		if !sOK || !dOK {
			return false
		}
		if sUnbounded {
			return dUnbounded
		}
		if dUnbounded {
			return true
		}
		return dLen >= sLen
	}

	// 6. Temporal types: exact kind match + fractional-second precision >= source.
	if isArchiveTemporalType(s) || isArchiveTemporalType(d) {
		if s != d {
			return false
		}
		switch s {
		case "date", "year":
			return true
		default:
			defPrec := int64(0)
			if !isMySQL {
				defPrec = 6
			}
			sPrec := defPrec
			if sc.DatetimePrecision != nil {
				sPrec = *sc.DatetimePrecision
			}
			dPrec := defPrec
			if dc.DatetimePrecision != nil {
				dPrec = *dc.DatetimePrecision
			}
			return dPrec >= sPrec
		}
	}

	// 7. Boolean, UUID, JSON, JSONB.
	if s == "bool" || s == "boolean" || d == "bool" || d == "boolean" {
		return (s == "bool" || s == "boolean") && (d == "bool" || d == "boolean")
	}
	if s == "uuid" || d == "uuid" {
		return s == "uuid" && d == "uuid"
	}
	if s == "json" || d == "json" {
		return s == "json" && d == "json"
	}
	if s == "jsonb" || d == "jsonb" {
		return s == "jsonb" && d == "jsonb"
	}

	// 8. Bit strings.
	if s == "bit" || s == "varbit" || d == "bit" || d == "varbit" {
		if (s != "bit" && s != "varbit") || (d != "bit" && d != "varbit") {
			return false
		}
		if d == "bit" && s != "bit" {
			return false
		}
		sBits := archiveBitLength(sc)
		dBits := archiveBitLength(dc)
		if sBits != nil && dBits != nil {
			return *dBits >= *sBits
		}
		if sBits == nil && dBits == nil {
			return true
		}
		return dBits == nil && d == "varbit"
	}

	// 9. Any other type (enum, set, domain, custom): require exact data type AND exact column type.
	if s != d {
		return false
	}
	if sc.ColumnType != "" || dc.ColumnType != "" {
		return strings.EqualFold(strings.TrimSpace(sc.ColumnType), strings.TrimSpace(dc.ColumnType))
	}
	return true
}

func normalizeArchiveBaseType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "timestamp without time zone":
		return "timestamp"
	case "timestamp with time zone":
		return "timestamptz"
	case "time without time zone":
		return "time"
	case "time with time zone":
		return "timetz"
	case "character varying":
		return "varchar"
	case "character":
		return "bpchar"
	default:
		return strings.ToLower(strings.TrimSpace(t))
	}
}

func archiveIntBitWidth(t string) int {
	switch t {
	case "tinyint":
		return 8
	case "smallint", "int2":
		return 16
	case "mediumint":
		return 24
	case "int", "integer", "int4":
		return 32
	case "bigint", "int8":
		return 64
	default:
		return 0
	}
}

func archiveFloatBitWidth(t string) int {
	switch t {
	case "float", "float4", "real":
		return 32
	case "double", "float8", "double precision":
		return 64
	default:
		return 0
	}
}

func isArchiveStringType(t string) bool {
	switch t {
	case "char", "bpchar", "varchar", "tinytext", "text", "mediumtext", "longtext":
		return true
	default:
		return false
	}
}

func archiveMySQLCharsetCompatible(srcCS, dstCS string) bool {
	s := strings.ToLower(strings.TrimSpace(srcCS))
	d := strings.ToLower(strings.TrimSpace(dstCS))
	if s == "" || d == "" || s == d {
		return true
	}
	if d == "utf8mb4" {
		return true
	}
	if s == "ascii" && (d == "latin1" || d == "utf8" || d == "utf8mb3") {
		return true
	}
	return false
}

func archiveStringMaxLength(c ColumnMeta, normType string, isMySQL bool) (int64, bool, bool) {
	if c.CharMaxLength != nil && *c.CharMaxLength > 0 {
		return *c.CharMaxLength, false, true
	}
	if !isMySQL {
		if normType == "text" || normType == "varchar" {
			return 0, true, true
		}
		return 0, false, false
	}
	switch normType {
	case "tinytext":
		return 255, false, true
	case "text":
		return 65535, false, true
	case "mediumtext":
		return 16777215, false, true
	case "longtext":
		return 4294967295, false, true
	default:
		return 0, false, false
	}
}

func isArchiveBinaryType(t string) bool {
	switch t {
	case "binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob", "bytea":
		return true
	default:
		return false
	}
}

func archiveBinaryMaxLength(c ColumnMeta, normType string, isMySQL bool) (int64, bool, bool) {
	if !isMySQL && normType == "bytea" {
		return 0, true, true
	}
	if c.OctetMaxLength != nil && *c.OctetMaxLength > 0 {
		return *c.OctetMaxLength, false, true
	}
	if c.CharMaxLength != nil && *c.CharMaxLength > 0 {
		return *c.CharMaxLength, false, true
	}
	if isMySQL {
		switch normType {
		case "tinyblob":
			return 255, false, true
		case "blob":
			return 65535, false, true
		case "mediumblob":
			return 16777215, false, true
		case "longblob":
			return 4294967295, false, true
		}
	}
	return 0, false, false
}

func isArchiveTemporalType(t string) bool {
	switch t {
	case "date", "year", "time", "timetz", "datetime", "timestamp", "timestamptz":
		return true
	default:
		return false
	}
}

func archiveBitLength(c ColumnMeta) *int64 {
	if c.NumericPrecision != nil && *c.NumericPrecision > 0 {
		return c.NumericPrecision
	}
	if c.CharMaxLength != nil && *c.CharMaxLength > 0 {
		return c.CharMaxLength
	}
	return nil
}

// extractArchiveCopyColumnsFromTemplate parses the exact column list from a
// strict compiled archive CopySQLTemplate and rejects non-strict templates
// (such as legacy INSERT IGNORE or ON CONFLICT DO NOTHING).
func extractArchiveCopyColumnsFromTemplate(copyTmpl string, isPG bool) ([]string, bool) {
	trimmed := strings.TrimSpace(copyTmpl)
	upper := strings.ToUpper(trimmed)
	if !strings.HasPrefix(upper, "INSERT INTO ") ||
		strings.Contains(upper, "INSERT IGNORE") ||
		strings.Contains(upper, "ON CONFLICT") {
		return nil, false
	}
	openIdx := strings.IndexByte(trimmed, '(')
	if openIdx < 0 {
		return nil, false
	}
	selectMarker := ") SELECT "
	closeIdx := strings.Index(trimmed[openIdx+1:], selectMarker)
	if closeIdx < 0 {
		return nil, false
	}
	rawCols := trimmed[openIdx+1 : openIdx+1+closeIdx]
	quote := byte('`')
	if isPG {
		quote = '"'
	}
	cols, ok := parseQuotedIdentList(rawCols, quote)
	if !ok || len(cols) == 0 {
		return nil, false
	}
	// Verify SELECT list matches INSERT target column list identically.
	afterSelect := trimmed[openIdx+1+closeIdx+len(selectMarker):]
	fromIdx := strings.Index(afterSelect, " FROM ")
	if fromIdx < 0 || strings.TrimSpace(afterSelect[:fromIdx]) != strings.TrimSpace(rawCols) {
		return nil, false
	}
	return cols, true
}

func parseQuotedIdentList(raw string, quote byte) ([]string, bool) {
	var cols []string
	i := 0
	n := len(raw)
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		if i >= n || raw[i] != quote {
			return nil, false
		}
		i++
		var b strings.Builder
		closed := false
		for i < n {
			if raw[i] == quote {
				if i+1 < n && raw[i+1] == quote {
					b.WriteByte(quote)
					i += 2
					continue
				}
				i++
				closed = true
				break
			}
			b.WriteByte(raw[i])
			i++
		}
		if !closed || b.Len() == 0 {
			return nil, false
		}
		cols = append(cols, b.String())
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		if i < n {
			if raw[i] != ',' {
				return nil, false
			}
			i++
		}
	}
	return cols, len(cols) > 0
}

// VerifyArchiveDeleteSQLMatches parses candidateSQL with the dialect AST parser
// and verifies it is a single-table DELETE matching the exact qualified table
// and AST-normalized WHERE predicate of a validated throttled_archive operation.
func VerifyArchiveDeleteSQLMatches(
	engine, databaseName, schemaName, expectedTable, expectedRenderedWhere, candidateSQL string,
) error {
	eng := strings.ToLower(strings.TrimSpace(engine))
	cleaned, err := preValidateSQLText(eng, candidateSQL)
	if err != nil {
		return fmt.Errorf("%w: archive SQL failed pre-validation: %v", ErrPlanRejected, err)
	}
	switch eng {
	case model.DBExecEngineMySQL, model.DBExecEngineTiDB:
		parser, err := getMySQLParser()
		if err != nil {
			return fmt.Errorf("%w: mysql parser unavailable", ErrPlanRejected)
		}
		stmt, err := parser.Parse(cleaned)
		if err != nil || stmt == nil {
			return fmt.Errorf("%w: archive SQL must be a single valid DELETE statement", ErrPlanRejected)
		}
		del, ok := stmt.(*sqlparser.Delete)
		if !ok || del == nil {
			return fmt.Errorf("%w: archive SQL must be a DELETE statement", ErrPlanRejected)
		}
		if del.With != nil || len(del.Targets) > 0 || len(del.OrderBy) > 0 || del.Limit != nil || del.Where == nil || del.Where.Expr == nil {
			return fmt.Errorf("%w: archive DELETE SQL must not contain CTE, multi-table targets, ORDER BY, LIMIT, or missing WHERE", ErrPlanRejected)
		}
		explicitDB, parsedTbl, tErr := extractMySQLSingleTable(del.TableExprs, databaseName)
		if tErr != nil {
			return fmt.Errorf("%w: %v", ErrPlanRejected, tErr)
		}
		if explicitDB != "" && !strings.EqualFold(explicitDB, databaseName) {
			return fmt.Errorf("%w: archive SQL database %q does not match plan database %q", ErrPlanRejected, explicitDB, databaseName)
		}
		if !strings.EqualFold(parsedTbl, expectedTable) {
			return fmt.Errorf("%w: archive SQL table %q does not match archiveOptions.tableName %q", ErrPlanRejected, parsedTbl, expectedTable)
		}
		var refCols []string
		rendered, tv, hasConstOnly, rejCode := evalAndRenderMySQLArchiveExpr(del.Where.Expr, expectedTable, &refCols)
		if rejCode != "" || tv == triTrue || hasConstOnly || len(refCols) == 0 {
			return fmt.Errorf("%w: archive SQL WHERE predicate is unsafe or tautological", ErrPlanRejected)
		}
		if rendered != expectedRenderedWhere {
			return fmt.Errorf("%w: archive SQL WHERE predicate does not match archiveOptions.wherePredicate", ErrPlanRejected)
		}
		return nil

	case model.DBExecEnginePostgreSQL:
		if err := pgsql.EnsureInitialized(); err != nil {
			return fmt.Errorf("%w: postgres parser unavailable", ErrPlanRejected)
		}
		if schemaName == "" {
			schemaName = "public"
		}
		tree, err := pgquery.Parse(cleaned)
		if err != nil || tree == nil || len(tree.Stmts) != 1 || tree.Stmts[0].GetStmt() == nil {
			return fmt.Errorf("%w: archive SQL must be a single valid PostgreSQL DELETE statement", ErrPlanRejected)
		}
		del := tree.Stmts[0].GetStmt().GetDeleteStmt()
		if del == nil {
			return fmt.Errorf("%w: archive SQL must be a DELETE statement", ErrPlanRejected)
		}
		if del.GetWithClause() != nil || len(del.GetUsingClause()) > 0 || len(del.GetReturningList()) > 0 || del.GetWhereClause() == nil {
			return fmt.Errorf("%w: archive DELETE SQL must not contain CTE, USING, RETURNING, or missing WHERE", ErrPlanRejected)
		}
		rv := del.GetRelation()
		if rv == nil {
			return fmt.Errorf("%w: archive DELETE missing target relation", ErrPlanRejected)
		}
		if rv.GetSchemaname() != "" && rv.GetSchemaname() != schemaName {
			return fmt.Errorf("%w: archive SQL schema %q does not match plan schema %q", ErrPlanRejected, rv.GetSchemaname(), schemaName)
		}
		if rv.GetRelname() != expectedTable {
			return fmt.Errorf("%w: archive SQL table %q does not match archiveOptions.tableName %q", ErrPlanRejected, rv.GetRelname(), expectedTable)
		}
		var refCols []string
		rendered, tv, hasConstOnly, rejCode := evalAndRenderPGArchiveExpr(del.GetWhereClause(), expectedTable, &refCols)
		if rejCode != "" || tv == triTrue || hasConstOnly || len(refCols) == 0 {
			return fmt.Errorf("%w: archive SQL WHERE predicate is unsafe or tautological", ErrPlanRejected)
		}
		if rendered != expectedRenderedWhere {
			return fmt.Errorf("%w: archive SQL WHERE predicate does not match archiveOptions.wherePredicate", ErrPlanRejected)
		}
		return nil

	default:
		return ErrUnsupportedEngine
	}
}

// CompileArchivePlan builds the single immutable compiled throttled_archive step
// from a verified ArchiveValidationResult.
func CompileArchivePlan(val ArchiveValidationResult) ([]model.SQLExecPlanStep, error) {
	if !val.Estimate.Safe {
		return nil, fmt.Errorf("%w: archive plan rejected (%s)", ErrPlanRejected, strings.Join(val.Estimate.RejectionReasons, ", "))
	}
	eng := val.Estimate.Engine
	meta := val.SourceMeta
	pkCol := meta.PrimaryKeyColumns[0]
	pkType := meta.PrimaryKeyDataType
	whereSQL := val.RenderedWhere

	var (
		qSrc       string
		qPK        string
		copyTmpl   string
		deleteTmpl string
		lockSQL    string
		rendered   string
	)
	if eng == model.DBExecEnginePostgreSQL {
		qSrc = quotePGIdent(meta.SchemaName) + "." + quotePGIdent(meta.TableName)
		qPK = quotePGIdent(pkCol)
		lockSQL = fmt.Sprintf(
			"SELECT %s FROM %s WHERE (%s(%s)) ORDER BY %s ASC LIMIT %s FOR UPDATE",
			qPK, qSrc, cursorPredicatePlaceholder, whereSQL, qPK, batchSizePlaceholder,
		)
		deleteTmpl = fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s) AND (%s)", qSrc, qPK, pkListPlaceholder, whereSQL)
		rendered = fmt.Sprintf("DELETE FROM %s WHERE (%s)", qSrc, whereSQL)
		if val.Estimate.ArchiveAction == model.ArchiveActionCopyThenDelete {
			qDst := quotePGIdent(meta.SchemaName) + "." + quotePGIdent(val.Estimate.ArchiveTargetTable)
			cols := make([]string, len(val.CopyColumns))
			for i, c := range val.CopyColumns {
				cols[i] = quotePGIdent(c)
			}
			colList := strings.Join(cols, ", ")
			copyTmpl = fmt.Sprintf(
				"INSERT INTO %s (%s) SELECT %s FROM %s WHERE %s IN (%s) AND (%s)",
				qDst, colList, colList, qSrc, qPK, pkListPlaceholder, whereSQL,
			)
			rendered = fmt.Sprintf("ARCHIVE COPY %s -> %s THEN DELETE WHERE (%s)", qSrc, qDst, whereSQL)
		}
	} else {
		qSrc = quoteMySQLIdent(meta.DatabaseName) + "." + quoteMySQLIdent(meta.TableName)
		qPK = quoteMySQLIdent(pkCol)
		lockSQL = fmt.Sprintf(
			"SELECT %s FROM %s WHERE (%s(%s)) ORDER BY %s ASC LIMIT %s FOR UPDATE",
			qPK, qSrc, cursorPredicatePlaceholder, whereSQL, qPK, batchSizePlaceholder,
		)
		deleteTmpl = fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s) AND (%s)", qSrc, qPK, pkListPlaceholder, whereSQL)
		rendered = fmt.Sprintf("DELETE FROM %s WHERE (%s)", qSrc, whereSQL)
		if val.Estimate.ArchiveAction == model.ArchiveActionCopyThenDelete {
			qDst := quoteMySQLIdent(meta.DatabaseName) + "." + quoteMySQLIdent(val.Estimate.ArchiveTargetTable)
			cols := make([]string, len(val.CopyColumns))
			for i, c := range val.CopyColumns {
				cols[i] = quoteMySQLIdent(c)
			}
			colList := strings.Join(cols, ", ")
			copyTmpl = fmt.Sprintf(
				"INSERT INTO %s (%s) SELECT %s FROM %s WHERE %s IN (%s) AND (%s)",
				qDst, colList, colList, qSrc, qPK, pkListPlaceholder, whereSQL,
			)
			rendered = fmt.Sprintf("ARCHIVE COPY %s -> %s THEN DELETE WHERE (%s)", qSrc, qDst, whereSQL)
		}
	}

	return []model.SQLExecPlanStep{{
		Ordinal:            1,
		Kind:               model.SQLExecModeThrottledArchive,
		DMLKind:            "delete",
		DatabaseName:       meta.DatabaseName,
		SchemaName:         meta.SchemaName,
		TableName:          meta.TableName,
		StorageEngine:      meta.StorageEngine,
		PKColumn:           pkCol,
		PKType:             pkType,
		WherePredicate:     whereSQL,
		LockSelectSQL:      lockSQL,
		CopySQLTemplate:    copyTmpl,
		ApplySQLTemplate:   deleteTmpl,
		ArchiveAction:      val.Estimate.ArchiveAction,
		ArchiveTargetTable: val.Estimate.ArchiveTargetTable,
		EstimatedRows:      val.Estimate.EstimatedRows,
		RenderedSQL:        rendered,
	}}, nil
}
