package sqlexec

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"

	"vitess.io/vitess/go/vt/sqlparser"

	"github.com/fan/controlhub/internal/model"
)

var (
	mysqlExecParserOnce sync.Once
	mysqlExecParser     *sqlparser.Parser
	mysqlExecParserErr  error
)

func getMySQLParser() (*sqlparser.Parser, error) {
	mysqlExecParserOnce.Do(func() {
		mysqlExecParser, mysqlExecParserErr = sqlparser.New(sqlparser.Options{MySQLServerVersion: "8.0.36"})
	})
	return mysqlExecParser, mysqlExecParserErr
}

type parsedMySQLDML struct {
	dmlKind      string // "update" or "delete"
	dbQualifier  string
	tableName    string
	setExprs     []renderedAssignment
	whereExpr    sqlparser.Expr
	modifiedCols []string
}

type renderedAssignment struct {
	column string
	rhsSQL string
}

func parseMySQLStatement(databaseName, cleanSQL string) (parsedMySQLDML, error) {
	parser, err := getMySQLParser()
	if err != nil {
		return parsedMySQLDML{}, fmt.Errorf("%w: mysql parser initialization failed", ErrPlanRejected)
	}
	stmt, err := parser.Parse(cleanSQL)
	if err != nil {
		return parsedMySQLDML{}, fmt.Errorf("%w: invalid or incomplete MySQL DML syntax", ErrPlanRejected)
	}
	if stmt == nil {
		return parsedMySQLDML{}, fmt.Errorf("%w: empty MySQL statement", ErrPlanRejected)
	}

	switch s := stmt.(type) {
	case *sqlparser.Update:
		if s.With != nil {
			return parsedMySQLDML{}, fmt.Errorf("%w: WITH CTEs are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if s.Ignore {
			return parsedMySQLDML{}, fmt.Errorf("%w: UPDATE IGNORE is forbidden in dml_single_tx", ErrPlanRejected)
		}
		if len(s.OrderBy) > 0 || s.Limit != nil {
			return parsedMySQLDML{}, fmt.Errorf("%w: ORDER BY and LIMIT clauses are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if s.Where == nil || s.Where.Expr == nil {
			return parsedMySQLDML{}, fmt.Errorf("%w: UPDATE requires an explicit bounded primary-key WHERE clause", ErrPlanRejected)
		}
		dbQual, tblName, err := extractMySQLSingleTable(s.TableExprs, databaseName)
		if err != nil {
			return parsedMySQLDML{}, err
		}
		if len(s.Exprs) == 0 {
			return parsedMySQLDML{}, fmt.Errorf("%w: UPDATE must assign at least one column", ErrPlanRejected)
		}
		seenCols := make(map[string]struct{}, len(s.Exprs))
		assigns := make([]renderedAssignment, 0, len(s.Exprs))
		modCols := make([]string, 0, len(s.Exprs))
		for _, upd := range s.Exprs {
			if upd == nil || upd.Name == nil {
				return parsedMySQLDML{}, fmt.Errorf("%w: malformed UPDATE assignment", ErrPlanRejected)
			}
			colName, cErr := extractMySQLColumnName(upd.Name, tblName)
			if cErr != nil {
				return parsedMySQLDML{}, cErr
			}
			lowerCol := strings.ToLower(colName)
			if _, dup := seenCols[lowerCol]; dup {
				return parsedMySQLDML{}, fmt.Errorf("%w: duplicate assignment to column %q", ErrPlanRejected, colName)
			}
			seenCols[lowerCol] = struct{}{}
			rhsSQL, rErr := renderMySQLConstExpr(upd.Expr)
			if rErr != nil {
				return parsedMySQLDML{}, fmt.Errorf("%w: assignment to %q must be a deterministic constant literal (%v)", ErrPlanRejected, colName, rErr)
			}
			assigns = append(assigns, renderedAssignment{column: colName, rhsSQL: rhsSQL})
			modCols = append(modCols, colName)
		}
		return parsedMySQLDML{
			dmlKind:      "update",
			dbQualifier:  dbQual,
			tableName:    tblName,
			setExprs:     assigns,
			whereExpr:    s.Where.Expr,
			modifiedCols: modCols,
		}, nil

	case *sqlparser.Delete:
		if s.With != nil {
			return parsedMySQLDML{}, fmt.Errorf("%w: WITH CTEs are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if s.Ignore {
			return parsedMySQLDML{}, fmt.Errorf("%w: DELETE IGNORE is forbidden in dml_single_tx", ErrPlanRejected)
		}
		if len(s.Targets) > 0 {
			return parsedMySQLDML{}, fmt.Errorf("%w: multi-table DELETE is forbidden in dml_single_tx", ErrPlanRejected)
		}
		if len(s.OrderBy) > 0 || s.Limit != nil {
			return parsedMySQLDML{}, fmt.Errorf("%w: ORDER BY and LIMIT clauses are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if s.Where == nil || s.Where.Expr == nil {
			return parsedMySQLDML{}, fmt.Errorf("%w: DELETE requires an explicit bounded primary-key WHERE clause", ErrPlanRejected)
		}
		dbQual, tblName, err := extractMySQLSingleTable(s.TableExprs, databaseName)
		if err != nil {
			return parsedMySQLDML{}, err
		}
		return parsedMySQLDML{
			dmlKind:     "delete",
			dbQualifier: dbQual,
			tableName:   tblName,
			whereExpr:   s.Where.Expr,
		}, nil

	default:
		return parsedMySQLDML{}, fmt.Errorf("%w: only single-table UPDATE or DELETE is supported in dml_single_tx", ErrPlanRejected)
	}
}

func extractMySQLSingleTable(exprs sqlparser.TableExprs, approvedDB string) (string, string, error) {
	if len(exprs) != 1 {
		return "", "", fmt.Errorf("%w: exactly one base table is required (joins are forbidden)", ErrPlanRejected)
	}
	aliased, ok := exprs[0].(*sqlparser.AliasedTableExpr)
	if !ok || aliased == nil {
		return "", "", fmt.Errorf("%w: joins and derived tables are forbidden in dml_single_tx", ErrPlanRejected)
	}
	if !aliased.As.IsEmpty() {
		return "", "", fmt.Errorf("%w: table aliases are forbidden in dml_single_tx", ErrPlanRejected)
	}
	if len(aliased.Partitions) > 0 || aliased.Hints != nil {
		return "", "", fmt.Errorf("%w: table partitions and index hints are forbidden in dml_single_tx", ErrPlanRejected)
	}
	tn, ok := aliased.Expr.(sqlparser.TableName)
	if !ok || tn.Name.IsEmpty() {
		return "", "", fmt.Errorf("%w: derived tables and subqueries are forbidden in dml_single_tx", ErrPlanRejected)
	}
	dbQual := tn.Qualifier.String()
	if dbQual != "" && !strings.EqualFold(dbQual, approvedDB) {
		return "", "", fmt.Errorf("%w: cross-database reference %q does not match approved database %q", ErrPlanRejected, dbQual, approvedDB)
	}
	return dbQual, tn.Name.String(), nil
}

func extractMySQLColumnName(col *sqlparser.ColName, tableName string) (string, error) {
	if col == nil || col.Name.IsEmpty() {
		return "", fmt.Errorf("%w: empty column name", ErrPlanRejected)
	}
	if !col.Qualifier.Qualifier.IsEmpty() {
		return "", fmt.Errorf("%w: database-qualified column reference is forbidden", ErrPlanRejected)
	}
	if !col.Qualifier.Name.IsEmpty() && !strings.EqualFold(col.Qualifier.Name.String(), tableName) {
		return "", fmt.Errorf("%w: column qualifier %q does not match target table %q", ErrPlanRejected, col.Qualifier.Name.String(), tableName)
	}
	return col.Name.String(), nil
}

func parseMySQLDMLTarget(databaseName, cleanSQL string) (ParsedDMLTarget, error) {
	parsed, err := parseMySQLStatement(databaseName, cleanSQL)
	if err != nil {
		return ParsedDMLTarget{}, err
	}
	refCols := make([]string, 0)
	if _, _, err := validateAndRenderMySQLPredicate(parsed.whereExpr, parsed.tableName, "", true, &refCols); err != nil {
		return ParsedDMLTarget{}, err
	}
	return ParsedDMLTarget{
		DMLKind:         parsed.dmlKind,
		DatabaseName:    parsed.dbQualifier,
		TableName:       parsed.tableName,
		ModifiedColumns: parsed.modifiedCols,
		ReferencedCols:  refCols,
	}, nil
}

func compileMySQLSingleTX(in CompileInput, cleanSQL, pkCol, pkType string) (model.SQLExecPlanStep, error) {
	parsed, err := parseMySQLStatement(in.DatabaseName, cleanSQL)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if !strings.EqualFold(parsed.tableName, in.TableMeta.TableName) {
		return model.SQLExecPlanStep{}, fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
	}
	refCols := make([]string, 0)
	whereSQL, hasBoundedPK, err := validateAndRenderMySQLPredicate(parsed.whereExpr, parsed.tableName, pkCol, true, &refCols)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if !hasBoundedPK {
		return model.SQLExecPlanStep{}, fmt.Errorf("%w: WHERE clause must include a top-level conjunctive bounded integer primary-key predicate on %q (=, IN, or BETWEEN); or switch executionMode to dml_batched for non-primary-key predicates", ErrPlanRejected, pkCol)
	}
	if err := validateTargetColumns(in.TableMeta, parsed.modifiedCols, refCols, pkCol, true); err != nil {
		return model.SQLExecPlanStep{}, err
	}

	qTable := quoteMySQLIdent(in.DatabaseName) + "." + quoteMySQLIdent(in.TableMeta.TableName)
	qPK := quoteMySQLIdent(pkCol)
	lockLimit := uint64(in.Bounds.MaxAffectedRows) + 1
	lockSelectSQL := fmt.Sprintf("SELECT %s FROM %s WHERE (%s) ORDER BY %s ASC LIMIT %d FOR UPDATE", qPK, qTable, whereSQL, qPK, lockLimit)

	var applyTemplate, renderedPreview string
	if parsed.dmlKind == "update" {
		parts := make([]string, len(parsed.setExprs))
		for i, a := range parsed.setExprs {
			parts[i] = quoteMySQLIdent(a.column) + " = " + a.rhsSQL
		}
		setClause := strings.Join(parts, ", ")
		applyTemplate = fmt.Sprintf("UPDATE %s SET %s WHERE %s IN (%s) AND (%s)", qTable, setClause, qPK, pkListPlaceholder, whereSQL)
		renderedPreview = fmt.Sprintf("UPDATE %s SET %s WHERE (%s)", qTable, setClause, whereSQL)
	} else {
		applyTemplate = fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s) AND (%s)", qTable, qPK, pkListPlaceholder, whereSQL)
		renderedPreview = fmt.Sprintf("DELETE FROM %s WHERE (%s)", qTable, whereSQL)
	}

	return model.SQLExecPlanStep{
		Ordinal:             1,
		Kind:                model.SQLExecModeDMLSingleTX,
		DMLKind:             parsed.dmlKind,
		DatabaseName:        in.DatabaseName,
		TableName:           in.TableMeta.TableName,
		StorageEngine:       in.TableMeta.StorageEngine,
		PKColumn:            pkCol,
		PKType:              pkType,
		ModifiedColumns:     append([]string(nil), parsed.modifiedCols...),
		ModifiedColumnTypes: buildModifiedColumnTypes(in.TableMeta, parsed.modifiedCols, true),
		LockSelectSQL:       lockSelectSQL,
		ApplySQLTemplate:    applyTemplate,
		RenderedSQL:         renderedPreview,
	}, nil
}

func compileMySQLBatched(in CompileInput, cleanSQL, pkCol, pkType string) (model.SQLExecPlanStep, error) {
	parsed, err := parseMySQLStatement(in.DatabaseName, cleanSQL)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if !strings.EqualFold(parsed.tableName, in.TableMeta.TableName) {
		return model.SQLExecPlanStep{}, fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
	}
	refCols := make([]string, 0)
	whereSQL, _, err := validateAndRenderMySQLPredicate(parsed.whereExpr, parsed.tableName, pkCol, true, &refCols)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if err := validateTargetColumns(in.TableMeta, parsed.modifiedCols, refCols, pkCol, true); err != nil {
		return model.SQLExecPlanStep{}, err
	}

	qTable := quoteMySQLIdent(in.DatabaseName) + "." + quoteMySQLIdent(in.TableMeta.TableName)
	qPK := quoteMySQLIdent(pkCol)
	lockSelectSQL := fmt.Sprintf(
		"SELECT %s FROM %s WHERE (%s(%s)) ORDER BY %s ASC LIMIT %s FOR UPDATE",
		qPK, qTable, cursorPredicatePlaceholder, whereSQL, qPK, batchSizePlaceholder,
	)

	var setClause, applyTemplate, renderedPreview string
	if parsed.dmlKind == "update" {
		parts := make([]string, len(parsed.setExprs))
		for i, a := range parsed.setExprs {
			parts[i] = quoteMySQLIdent(a.column) + " = " + a.rhsSQL
		}
		setClause = strings.Join(parts, ", ")
		applyTemplate = fmt.Sprintf("UPDATE %s SET %s WHERE %s IN (%s) AND (%s)", qTable, setClause, qPK, pkListPlaceholder, whereSQL)
		renderedPreview = fmt.Sprintf("UPDATE %s SET %s WHERE (%s)", qTable, setClause, whereSQL)
	} else {
		applyTemplate = fmt.Sprintf("DELETE FROM %s WHERE %s IN (%s) AND (%s)", qTable, qPK, pkListPlaceholder, whereSQL)
		renderedPreview = fmt.Sprintf("DELETE FROM %s WHERE (%s)", qTable, whereSQL)
	}

	return model.SQLExecPlanStep{
		Ordinal:             1,
		Kind:                model.SQLExecModeDMLBatched,
		DMLKind:             parsed.dmlKind,
		DatabaseName:        in.DatabaseName,
		TableName:           in.TableMeta.TableName,
		StorageEngine:       in.TableMeta.StorageEngine,
		PKColumn:            pkCol,
		PKType:              pkType,
		ModifiedColumns:     append([]string(nil), parsed.modifiedCols...),
		ModifiedColumnTypes: buildModifiedColumnTypes(in.TableMeta, parsed.modifiedCols, true),
		WherePredicate:      whereSQL,
		SetClause:           setClause,
		LockSelectSQL:       lockSelectSQL,
		ApplySQLTemplate:    applyTemplate,
		RenderedSQL:         renderedPreview,
	}, nil
}

// validateAndRenderMySQLPredicate enforces the closed predicate grammar:
//   - Only column-vs-constant comparisons, IN, NOT IN, BETWEEN, IS [NOT] NULL
//   - Zero subqueries, zero function calls, zero variables, zero tautologies
//   - Top-level AND spine must contain at least one bounded integer PK predicate
//     (pk = <int>, pk IN (<ints>), or pk BETWEEN <intA> AND <intB> with a <= b).
func validateAndRenderMySQLPredicate(
	expr sqlparser.Expr,
	tableName, pkCol string,
	inTopAndSpine bool,
	refCols *[]string,
) (rendered string, hasBoundedPK bool, err error) {
	if expr == nil {
		return "", false, fmt.Errorf("%w: empty WHERE predicate", ErrPlanRejected)
	}
	switch e := expr.(type) {
	case *sqlparser.AndExpr:
		lSQL, lPK, lErr := validateAndRenderMySQLPredicate(e.Left, tableName, pkCol, inTopAndSpine, refCols)
		if lErr != nil {
			return "", false, lErr
		}
		rSQL, rPK, rErr := validateAndRenderMySQLPredicate(e.Right, tableName, pkCol, inTopAndSpine, refCols)
		if rErr != nil {
			return "", false, rErr
		}
		return "(" + lSQL + " AND " + rSQL + ")", lPK || rPK, nil

	case *sqlparser.OrExpr:
		// An OR branch can NEVER establish the top-level bounded PK guarantee.
		lSQL, _, lErr := validateAndRenderMySQLPredicate(e.Left, tableName, pkCol, false, refCols)
		if lErr != nil {
			return "", false, lErr
		}
		rSQL, _, rErr := validateAndRenderMySQLPredicate(e.Right, tableName, pkCol, false, refCols)
		if rErr != nil {
			return "", false, rErr
		}
		return "(" + lSQL + " OR " + rSQL + ")", false, nil

	case *sqlparser.ComparisonExpr:
		return renderMySQLComparison(e, tableName, pkCol, inTopAndSpine, refCols)

	case *sqlparser.BetweenExpr:
		return renderMySQLBetween(e, tableName, pkCol, inTopAndSpine, refCols)

	case *sqlparser.IsExpr:
		col, ok := e.Left.(*sqlparser.ColName)
		if !ok {
			return "", false, fmt.Errorf("%w: IS [NOT] NULL predicate requires a column reference", ErrPlanRejected)
		}
		colName, cErr := extractMySQLColumnName(col, tableName)
		if cErr != nil {
			return "", false, cErr
		}
		*refCols = append(*refCols, colName)
		switch e.Right {
		case sqlparser.IsNullOp:
			return quoteMySQLIdent(colName) + " IS NULL", false, nil
		case sqlparser.IsNotNullOp:
			return quoteMySQLIdent(colName) + " IS NOT NULL", false, nil
		default:
			return "", false, fmt.Errorf("%w: unsupported IS expression in WHERE", ErrPlanRejected)
		}

	default:
		return "", false, fmt.Errorf("%w: unsupported expression %T in WHERE (subqueries, functions, and tautologies are forbidden)", ErrPlanRejected, expr)
	}
}

func renderMySQLComparison(
	e *sqlparser.ComparisonExpr,
	tableName, pkCol string,
	inTopAndSpine bool,
	refCols *[]string,
) (string, bool, error) {
	if e.Escape != nil {
		return "", false, fmt.Errorf("%w: LIKE/ESCAPE is unsupported in dml_single_tx", ErrPlanRejected)
	}
	if e.Operator == sqlparser.InOp || e.Operator == sqlparser.NotInOp {
		col, ok := e.Left.(*sqlparser.ColName)
		if !ok {
			return "", false, fmt.Errorf("%w: IN/NOT IN requires a column on the left side", ErrPlanRejected)
		}
		colName, cErr := extractMySQLColumnName(col, tableName)
		if cErr != nil {
			return "", false, cErr
		}
		tuple, ok := e.Right.(sqlparser.ValTuple)
		if !ok || len(tuple) == 0 {
			return "", false, fmt.Errorf("%w: IN/NOT IN requires a non-empty constant literal list", ErrPlanRejected)
		}
		*refCols = append(*refCols, colName)
		vals := make([]string, len(tuple))
		allInts := true
		for i, item := range tuple {
			if _, isInt := extractMySQLIntLiteral(item); !isInt {
				allInts = false
			}
			lit, lErr := renderMySQLConstExpr(item)
			if lErr != nil {
				return "", false, fmt.Errorf("%w: IN list element must be a constant literal", ErrPlanRejected)
			}
			vals[i] = lit
		}
		opStr := "IN"
		isBoundedPK := false
		if e.Operator == sqlparser.NotInOp {
			opStr = "NOT IN"
		} else if inTopAndSpine && pkCol != "" && strings.EqualFold(colName, pkCol) && allInts {
			isBoundedPK = true
		}
		return fmt.Sprintf("%s %s (%s)", quoteMySQLIdent(colName), opStr, strings.Join(vals, ", ")), isBoundedPK, nil
	}

	var opStr string
	var flippedOp string
	switch e.Operator {
	case sqlparser.EqualOp:
		opStr, flippedOp = "=", "="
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
		return "", false, fmt.Errorf("%w: comparison operator %q is forbidden in dml_single_tx", ErrPlanRejected, e.Operator.ToString())
	}

	var colName string
	var constExpr sqlparser.Expr
	if lCol, ok := e.Left.(*sqlparser.ColName); ok {
		if _, rIsCol := e.Right.(*sqlparser.ColName); rIsCol {
			return "", false, fmt.Errorf("%w: column-to-column comparisons are forbidden in dml_single_tx", ErrPlanRejected)
		}
		var cErr error
		colName, cErr = extractMySQLColumnName(lCol, tableName)
		if cErr != nil {
			return "", false, cErr
		}
		constExpr = e.Right
	} else if rCol, ok := e.Right.(*sqlparser.ColName); ok {
		var cErr error
		colName, cErr = extractMySQLColumnName(rCol, tableName)
		if cErr != nil {
			return "", false, cErr
		}
		constExpr = e.Left
		opStr = flippedOp
	} else {
		return "", false, fmt.Errorf("%w: constant-only comparisons and tautologies are forbidden in WHERE", ErrPlanRejected)
	}

	lit, lErr := renderMySQLConstExpr(constExpr)
	if lErr != nil {
		return "", false, fmt.Errorf("%w: WHERE comparison value must be a deterministic constant literal", ErrPlanRejected)
	}
	if lit == "NULL" {
		return "", false, fmt.Errorf("%w: use IS NULL / IS NOT NULL instead of = NULL", ErrPlanRejected)
	}
	*refCols = append(*refCols, colName)

	isBoundedPK := false
	if inTopAndSpine && pkCol != "" && opStr == "=" && strings.EqualFold(colName, pkCol) {
		if _, ok := extractMySQLIntLiteral(constExpr); ok {
			isBoundedPK = true
		}
	}
	return fmt.Sprintf("%s %s %s", quoteMySQLIdent(colName), opStr, lit), isBoundedPK, nil
}

func renderMySQLBetween(
	e *sqlparser.BetweenExpr,
	tableName, pkCol string,
	inTopAndSpine bool,
	refCols *[]string,
) (string, bool, error) {
	col, ok := e.Left.(*sqlparser.ColName)
	if !ok {
		return "", false, fmt.Errorf("%w: BETWEEN requires a column on the left side", ErrPlanRejected)
	}
	colName, cErr := extractMySQLColumnName(col, tableName)
	if cErr != nil {
		return "", false, cErr
	}
	fromSQL, err := renderMySQLConstExpr(e.From)
	if err != nil {
		return "", false, fmt.Errorf("%w: BETWEEN lower bound must be a constant literal", ErrPlanRejected)
	}
	toSQL, err := renderMySQLConstExpr(e.To)
	if err != nil {
		return "", false, fmt.Errorf("%w: BETWEEN upper bound must be a constant literal", ErrPlanRejected)
	}
	if fromSQL == "NULL" || toSQL == "NULL" {
		return "", false, fmt.Errorf("%w: BETWEEN bounds must not be NULL", ErrPlanRejected)
	}
	*refCols = append(*refCols, colName)

	if e.IsBetween {
		isBoundedPK := false
		if inTopAndSpine && pkCol != "" && strings.EqualFold(colName, pkCol) {
			lo, loOK := extractMySQLIntLiteral(e.From)
			hi, hiOK := extractMySQLIntLiteral(e.To)
			if !loOK || !hiOK {
				return "", false, fmt.Errorf("%w: primary-key BETWEEN bounds must be integer literals", ErrPlanRejected)
			}
			if lo.Cmp(hi) > 0 {
				return "", false, fmt.Errorf("%w: primary-key BETWEEN lower bound exceeds upper bound", ErrPlanRejected)
			}
			isBoundedPK = true
		}
		return fmt.Sprintf("%s BETWEEN %s AND %s", quoteMySQLIdent(colName), fromSQL, toSQL), isBoundedPK, nil
	}
	return fmt.Sprintf("%s NOT BETWEEN %s AND %s", quoteMySQLIdent(colName), fromSQL, toSQL), false, nil
}

func renderMySQLConstExpr(expr sqlparser.Expr) (string, error) {
	if expr == nil {
		return "", fmt.Errorf("nil expression")
	}
	switch v := expr.(type) {
	case *sqlparser.NullVal:
		return "NULL", nil
	case sqlparser.BoolVal:
		if v {
			return "TRUE", nil
		}
		return "FALSE", nil
	case *sqlparser.Literal:
		switch v.Type {
		case sqlparser.IntVal:
			if _, ok := new(big.Int).SetString(v.Val, 10); !ok {
				return "", fmt.Errorf("invalid integer literal")
			}
			return v.Val, nil
		case sqlparser.DecimalVal, sqlparser.FloatVal:
			if _, err := strconv.ParseFloat(v.Val, 64); err != nil {
				return "", fmt.Errorf("invalid numeric literal")
			}
			return v.Val, nil
		case sqlparser.StrVal:
			return quoteMySQLStringLiteral(v.Val), nil
		default:
			return "", fmt.Errorf("unsupported literal type %v", v.Type)
		}
	case *sqlparser.UnaryExpr:
		if v.Operator != sqlparser.UMinusOp && v.Operator != sqlparser.UPlusOp {
			return "", fmt.Errorf("unsupported unary operator")
		}
		lit, ok := v.Expr.(*sqlparser.Literal)
		if !ok || (lit.Type != sqlparser.IntVal && lit.Type != sqlparser.DecimalVal && lit.Type != sqlparser.FloatVal) {
			return "", fmt.Errorf("unary sign allowed only on numeric literal")
		}
		if v.Operator == sqlparser.UMinusOp {
			return "-" + lit.Val, nil
		}
		return lit.Val, nil
	default:
		return "", fmt.Errorf("non-constant expression %T", expr)
	}
}

func extractMySQLIntLiteral(expr sqlparser.Expr) (*big.Int, bool) {
	switch v := expr.(type) {
	case *sqlparser.Literal:
		if v.Type != sqlparser.IntVal {
			return nil, false
		}
		n, ok := new(big.Int).SetString(v.Val, 10)
		return n, ok
	case *sqlparser.UnaryExpr:
		if v.Operator != sqlparser.UMinusOp && v.Operator != sqlparser.UPlusOp {
			return nil, false
		}
		lit, ok := v.Expr.(*sqlparser.Literal)
		if !ok || lit.Type != sqlparser.IntVal {
			return nil, false
		}
		n, ok := new(big.Int).SetString(lit.Val, 10)
		if !ok {
			return nil, false
		}
		if v.Operator == sqlparser.UMinusOp {
			n.Neg(n)
		}
		return n, true
	default:
		return nil, false
	}
}
