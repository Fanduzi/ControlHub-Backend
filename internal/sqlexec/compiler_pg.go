package sqlexec

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

type parsedPGDML struct {
	dmlKind      string // "update" or "delete"
	schemaName   string
	tableName    string
	setExprs     []renderedAssignment
	whereNode    *pg.Node
	modifiedCols []string
}

func parsePGStatement(databaseName, defaultSchema, cleanSQL string) (parsedPGDML, error) {
	if err := pgsql.EnsureInitialized(); err != nil {
		return parsedPGDML{}, fmt.Errorf("%w: postgresql parser initialization failed", ErrPlanRejected)
	}
	tree, err := pgquery.Parse(cleanSQL)
	if err != nil || tree == nil || len(tree.Stmts) == 0 || tree.Stmts[0].GetStmt() == nil {
		return parsedPGDML{}, fmt.Errorf("%w: invalid or incomplete PostgreSQL DML syntax", ErrPlanRejected)
	}
	if len(tree.Stmts) > 1 {
		return parsedPGDML{}, fmt.Errorf("%w: multi-statement PostgreSQL scripts are forbidden", ErrPlanRejected)
	}

	if strings.TrimSpace(defaultSchema) == "" {
		defaultSchema = "public"
	}

	root := tree.Stmts[0].GetStmt()
	switch n := root.Node.(type) {
	case *pg.Node_UpdateStmt:
		u := n.UpdateStmt
		if u.GetWithClause() != nil {
			return parsedPGDML{}, fmt.Errorf("%w: WITH CTEs are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if len(u.GetFromClause()) > 0 {
			return parsedPGDML{}, fmt.Errorf("%w: UPDATE ... FROM joins are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if len(u.GetReturningList()) > 0 {
			return parsedPGDML{}, fmt.Errorf("%w: RETURNING clause is forbidden in dml_single_tx", ErrPlanRejected)
		}
		if u.GetWhereClause() == nil {
			return parsedPGDML{}, fmt.Errorf("%w: UPDATE requires an explicit bounded primary-key WHERE clause", ErrPlanRejected)
		}
		sc, tbl, err := extractPGRangeVar(u.GetRelation(), databaseName, defaultSchema)
		if err != nil {
			return parsedPGDML{}, err
		}
		if len(u.GetTargetList()) == 0 {
			return parsedPGDML{}, fmt.Errorf("%w: UPDATE must assign at least one column", ErrPlanRejected)
		}
		seenCols := make(map[string]struct{}, len(u.GetTargetList()))
		assigns := make([]renderedAssignment, 0, len(u.GetTargetList()))
		modCols := make([]string, 0, len(u.GetTargetList()))
		for _, tNode := range u.GetTargetList() {
			rt := tNode.GetResTarget()
			if rt == nil || strings.TrimSpace(rt.GetName()) == "" || len(rt.GetIndirection()) > 0 {
				return parsedPGDML{}, fmt.Errorf("%w: unsupported UPDATE target column syntax", ErrPlanRejected)
			}
			colName := rt.GetName()
			if _, dup := seenCols[colName]; dup {
				return parsedPGDML{}, fmt.Errorf("%w: duplicate assignment to column %q", ErrPlanRejected, colName)
			}
			seenCols[colName] = struct{}{}
			rhsSQL, rErr := renderPGConstNode(rt.GetVal())
			if rErr != nil {
				return parsedPGDML{}, fmt.Errorf("%w: assignment to %q must be a deterministic constant literal (%v)", ErrPlanRejected, colName, rErr)
			}
			assigns = append(assigns, renderedAssignment{column: colName, rhsSQL: rhsSQL})
			modCols = append(modCols, colName)
		}
		return parsedPGDML{
			dmlKind:      "update",
			schemaName:   sc,
			tableName:    tbl,
			setExprs:     assigns,
			whereNode:    u.GetWhereClause(),
			modifiedCols: modCols,
		}, nil

	case *pg.Node_DeleteStmt:
		d := n.DeleteStmt
		if d.GetWithClause() != nil {
			return parsedPGDML{}, fmt.Errorf("%w: WITH CTEs are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if len(d.GetUsingClause()) > 0 {
			return parsedPGDML{}, fmt.Errorf("%w: DELETE ... USING joins are forbidden in dml_single_tx", ErrPlanRejected)
		}
		if len(d.GetReturningList()) > 0 {
			return parsedPGDML{}, fmt.Errorf("%w: RETURNING clause is forbidden in dml_single_tx", ErrPlanRejected)
		}
		if d.GetWhereClause() == nil {
			return parsedPGDML{}, fmt.Errorf("%w: DELETE requires an explicit bounded primary-key WHERE clause", ErrPlanRejected)
		}
		sc, tbl, err := extractPGRangeVar(d.GetRelation(), databaseName, defaultSchema)
		if err != nil {
			return parsedPGDML{}, err
		}
		return parsedPGDML{
			dmlKind:    "delete",
			schemaName: sc,
			tableName:  tbl,
			whereNode:  d.GetWhereClause(),
		}, nil

	default:
		return parsedPGDML{}, fmt.Errorf("%w: only single-table UPDATE or DELETE is supported in dml_single_tx", ErrPlanRejected)
	}
}

func extractPGRangeVar(rv *pg.RangeVar, approvedDB, defaultSchema string) (string, string, error) {
	if rv == nil || strings.TrimSpace(rv.GetRelname()) == "" {
		return "", "", fmt.Errorf("%w: missing target table", ErrPlanRejected)
	}
	if rv.GetAlias() != nil {
		return "", "", fmt.Errorf("%w: table aliases are forbidden in dml_single_tx", ErrPlanRejected)
	}
	if !rv.GetInh() {
		return "", "", fmt.Errorf("%w: ONLY table modifier is forbidden in dml_single_tx; inherited and partitioned tables are unsupported", ErrPlanRejected)
	}
	if cat := strings.TrimSpace(rv.GetCatalogname()); cat != "" && cat != approvedDB {
		return "", "", fmt.Errorf("%w: cross-database reference %q does not match approved database %q", ErrPlanRejected, cat, approvedDB)
	}
	sc := strings.TrimSpace(rv.GetSchemaname())
	if sc == "" {
		sc = defaultSchema
	} else if defaultSchema != "" && sc != defaultSchema {
		return "", "", fmt.Errorf("%w: target schema %q does not match requested schema %q", ErrPlanRejected, sc, defaultSchema)
	}
	return sc, rv.GetRelname(), nil
}

func parsePGDMLTarget(databaseName, schemaName, cleanSQL string) (ParsedDMLTarget, error) {
	parsed, err := parsePGStatement(databaseName, schemaName, cleanSQL)
	if err != nil {
		return ParsedDMLTarget{}, err
	}
	refCols := make([]string, 0)
	if _, _, err := validateAndRenderPGPredicate(parsed.whereNode, parsed.tableName, "", true, &refCols); err != nil {
		return ParsedDMLTarget{}, err
	}
	return ParsedDMLTarget{
		DMLKind:         parsed.dmlKind,
		DatabaseName:    databaseName,
		SchemaName:      parsed.schemaName,
		TableName:       parsed.tableName,
		ModifiedColumns: parsed.modifiedCols,
		ReferencedCols:  refCols,
	}, nil
}

func compilePGSingleTX(in CompileInput, cleanSQL, pkCol, pkType string) (model.SQLExecPlanStep, error) {
	schemaName := strings.TrimSpace(in.SchemaName)
	if schemaName == "" {
		schemaName = strings.TrimSpace(in.TableMeta.SchemaName)
	}
	if schemaName == "" {
		schemaName = "public"
	}
	parsed, err := parsePGStatement(in.DatabaseName, schemaName, cleanSQL)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if parsed.tableName != in.TableMeta.TableName {
		return model.SQLExecPlanStep{}, fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
	}
	refCols := make([]string, 0)
	whereSQL, hasBoundedPK, err := validateAndRenderPGPredicate(parsed.whereNode, parsed.tableName, pkCol, true, &refCols)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if !hasBoundedPK {
		return model.SQLExecPlanStep{}, fmt.Errorf("%w: WHERE clause must include a top-level conjunctive bounded integer primary-key predicate on %q (=, IN, or BETWEEN); or switch executionMode to dml_batched for non-primary-key predicates", ErrPlanRejected, pkCol)
	}
	if err := validateTargetColumns(in.TableMeta, parsed.modifiedCols, refCols, pkCol, false); err != nil {
		return model.SQLExecPlanStep{}, err
	}

	qTable := quotePGIdent(schemaName) + "." + quotePGIdent(in.TableMeta.TableName)
	qPK := quotePGIdent(pkCol)
	lockLimit := uint64(in.Bounds.MaxAffectedRows) + 1
	lockSelectSQL := fmt.Sprintf("SELECT %s FROM %s WHERE (%s) ORDER BY %s ASC LIMIT %d FOR UPDATE", qPK, qTable, whereSQL, qPK, lockLimit)

	var applyTemplate, renderedPreview string
	if parsed.dmlKind == "update" {
		parts := make([]string, len(parsed.setExprs))
		for i, a := range parsed.setExprs {
			parts[i] = quotePGIdent(a.column) + " = " + a.rhsSQL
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
		SchemaName:          schemaName,
		TableName:           in.TableMeta.TableName,
		StorageEngine:       in.TableMeta.StorageEngine,
		PKColumn:            pkCol,
		PKType:              pkType,
		ModifiedColumns:     append([]string(nil), parsed.modifiedCols...),
		ModifiedColumnTypes: buildModifiedColumnTypes(in.TableMeta, parsed.modifiedCols, false),
		LockSelectSQL:       lockSelectSQL,
		ApplySQLTemplate:    applyTemplate,
		RenderedSQL:         renderedPreview,
	}, nil
}

func compilePGBatched(in CompileInput, cleanSQL, pkCol, pkType string) (model.SQLExecPlanStep, error) {
	schemaName := strings.TrimSpace(in.SchemaName)
	if schemaName == "" {
		schemaName = strings.TrimSpace(in.TableMeta.SchemaName)
	}
	if schemaName == "" {
		schemaName = "public"
	}
	parsed, err := parsePGStatement(in.DatabaseName, schemaName, cleanSQL)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if parsed.tableName != in.TableMeta.TableName {
		return model.SQLExecPlanStep{}, fmt.Errorf("%w: target table mismatch", ErrPlanRejected)
	}
	refCols := make([]string, 0)
	whereSQL, _, err := validateAndRenderPGPredicate(parsed.whereNode, parsed.tableName, pkCol, true, &refCols)
	if err != nil {
		return model.SQLExecPlanStep{}, err
	}
	if err := validateTargetColumns(in.TableMeta, parsed.modifiedCols, refCols, pkCol, false); err != nil {
		return model.SQLExecPlanStep{}, err
	}

	qTable := quotePGIdent(schemaName) + "." + quotePGIdent(in.TableMeta.TableName)
	qPK := quotePGIdent(pkCol)
	lockSelectSQL := fmt.Sprintf(
		"SELECT %s FROM %s WHERE (%s(%s)) ORDER BY %s ASC LIMIT %s FOR UPDATE",
		qPK, qTable, cursorPredicatePlaceholder, whereSQL, qPK, batchSizePlaceholder,
	)

	var setClause, applyTemplate, renderedPreview string
	if parsed.dmlKind == "update" {
		parts := make([]string, len(parsed.setExprs))
		for i, a := range parsed.setExprs {
			parts[i] = quotePGIdent(a.column) + " = " + a.rhsSQL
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
		SchemaName:          schemaName,
		TableName:           in.TableMeta.TableName,
		StorageEngine:       in.TableMeta.StorageEngine,
		PKColumn:            pkCol,
		PKType:              pkType,
		ModifiedColumns:     append([]string(nil), parsed.modifiedCols...),
		ModifiedColumnTypes: buildModifiedColumnTypes(in.TableMeta, parsed.modifiedCols, false),
		WherePredicate:      whereSQL,
		SetClause:           setClause,
		LockSelectSQL:       lockSelectSQL,
		ApplySQLTemplate:    applyTemplate,
		RenderedSQL:         renderedPreview,
	}, nil
}

func validateAndRenderPGPredicate(
	node *pg.Node,
	tableName, pkCol string,
	inTopAndSpine bool,
	refCols *[]string,
) (string, bool, error) {
	if node == nil {
		return "", false, fmt.Errorf("%w: empty WHERE predicate", ErrPlanRejected)
	}
	switch n := node.Node.(type) {
	case *pg.Node_BoolExpr:
		be := n.BoolExpr
		switch be.GetBoolop() {
		case pg.BoolExprType_AND_EXPR:
			if len(be.GetArgs()) < 2 {
				return "", false, fmt.Errorf("%w: malformed AND expression", ErrPlanRejected)
			}
			parts := make([]string, 0, len(be.GetArgs()))
			anyPK := false
			for _, arg := range be.GetArgs() {
				pSQL, pPK, err := validateAndRenderPGPredicate(arg, tableName, pkCol, inTopAndSpine, refCols)
				if err != nil {
					return "", false, err
				}
				parts = append(parts, pSQL)
				if pPK {
					anyPK = true
				}
			}
			return "(" + strings.Join(parts, " AND ") + ")", anyPK, nil

		case pg.BoolExprType_OR_EXPR:
			if len(be.GetArgs()) < 2 {
				return "", false, fmt.Errorf("%w: malformed OR expression", ErrPlanRejected)
			}
			parts := make([]string, 0, len(be.GetArgs()))
			for _, arg := range be.GetArgs() {
				pSQL, _, err := validateAndRenderPGPredicate(arg, tableName, pkCol, false, refCols)
				if err != nil {
					return "", false, err
				}
				parts = append(parts, pSQL)
			}
			return "(" + strings.Join(parts, " OR ") + ")", false, nil

		default:
			return "", false, fmt.Errorf("%w: NOT boolean expressions are unsupported in dml_single_tx WHERE", ErrPlanRejected)
		}

	case *pg.Node_AExpr:
		return renderPGAExpr(n.AExpr, tableName, pkCol, inTopAndSpine, refCols)

	case *pg.Node_NullTest:
		nt := n.NullTest
		colName, ok, cErr := extractPGColumnRef(nt.GetArg(), tableName)
		if cErr != nil {
			return "", false, cErr
		}
		if !ok {
			return "", false, fmt.Errorf("%w: IS [NOT] NULL requires a column reference", ErrPlanRejected)
		}
		*refCols = append(*refCols, colName)
		if nt.GetNulltesttype() == pg.NullTestType_IS_NULL {
			return quotePGIdent(colName) + " IS NULL", false, nil
		}
		return quotePGIdent(colName) + " IS NOT NULL", false, nil

	default:
		return "", false, fmt.Errorf("%w: unsupported expression %T in PostgreSQL WHERE (subqueries, functions, and tautologies are forbidden)", ErrPlanRejected, node.Node)
	}
}

func renderPGAExpr(
	ae *pg.A_Expr,
	tableName, pkCol string,
	inTopAndSpine bool,
	refCols *[]string,
) (string, bool, error) {
	switch ae.GetKind() {
	case pg.A_Expr_Kind_AEXPR_IN:
		colName, ok, cErr := extractPGColumnRef(ae.GetLexpr(), tableName)
		if cErr != nil {
			return "", false, cErr
		}
		if !ok {
			return "", false, fmt.Errorf("%w: IN/NOT IN requires a column on the left side", ErrPlanRejected)
		}
		list := ae.GetRexpr().GetList()
		if list == nil || len(list.GetItems()) == 0 {
			return "", false, fmt.Errorf("%w: IN/NOT IN requires a non-empty constant literal list", ErrPlanRejected)
		}
		opName := extractPGExprOpName(ae.GetName())
		isNotIn := opName == "<>"
		if opName != "=" && !isNotIn {
			return "", false, fmt.Errorf("%w: unsupported IN operator %q", ErrPlanRejected, opName)
		}
		*refCols = append(*refCols, colName)
		vals := make([]string, len(list.GetItems()))
		allInts := true
		for i, item := range list.GetItems() {
			if _, isInt := extractPGIntLiteral(item); !isInt {
				allInts = false
			}
			lit, lErr := renderPGConstNode(item)
			if lErr != nil {
				return "", false, fmt.Errorf("%w: IN list element must be a constant literal", ErrPlanRejected)
			}
			vals[i] = lit
		}
		opStr := "IN"
		isBoundedPK := false
		if isNotIn {
			opStr = "NOT IN"
		} else if inTopAndSpine && pkCol != "" && colName == pkCol && allInts {
			isBoundedPK = true
		}
		return fmt.Sprintf("%s %s (%s)", quotePGIdent(colName), opStr, strings.Join(vals, ", ")), isBoundedPK, nil

	case pg.A_Expr_Kind_AEXPR_BETWEEN, pg.A_Expr_Kind_AEXPR_NOT_BETWEEN:
		colName, ok, cErr := extractPGColumnRef(ae.GetLexpr(), tableName)
		if cErr != nil {
			return "", false, cErr
		}
		if !ok {
			return "", false, fmt.Errorf("%w: BETWEEN requires a column on the left side", ErrPlanRejected)
		}
		list := ae.GetRexpr().GetList()
		if list == nil || len(list.GetItems()) != 2 {
			return "", false, fmt.Errorf("%w: malformed BETWEEN bounds", ErrPlanRejected)
		}
		fromSQL, err := renderPGConstNode(list.GetItems()[0])
		if err != nil || fromSQL == "NULL" {
			return "", false, fmt.Errorf("%w: BETWEEN lower bound must be a non-null constant literal", ErrPlanRejected)
		}
		toSQL, err := renderPGConstNode(list.GetItems()[1])
		if err != nil || toSQL == "NULL" {
			return "", false, fmt.Errorf("%w: BETWEEN upper bound must be a non-null constant literal", ErrPlanRejected)
		}
		*refCols = append(*refCols, colName)
		if ae.GetKind() == pg.A_Expr_Kind_AEXPR_BETWEEN {
			isBoundedPK := false
			if inTopAndSpine && pkCol != "" && colName == pkCol {
				lo, loOK := extractPGIntLiteral(list.GetItems()[0])
				hi, hiOK := extractPGIntLiteral(list.GetItems()[1])
				if !loOK || !hiOK {
					return "", false, fmt.Errorf("%w: primary-key BETWEEN bounds must be integer literals", ErrPlanRejected)
				}
				if lo.Cmp(hi) > 0 {
					return "", false, fmt.Errorf("%w: primary-key BETWEEN lower bound exceeds upper bound", ErrPlanRejected)
				}
				isBoundedPK = true
			}
			return fmt.Sprintf("%s BETWEEN %s AND %s", quotePGIdent(colName), fromSQL, toSQL), isBoundedPK, nil
		}
		return fmt.Sprintf("%s NOT BETWEEN %s AND %s", quotePGIdent(colName), fromSQL, toSQL), false, nil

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
			return "", false, fmt.Errorf("%w: operator %q is forbidden in dml_single_tx WHERE", ErrPlanRejected, opName)
		}

		lCol, lIsCol, lErr := extractPGColumnRef(ae.GetLexpr(), tableName)
		if lErr != nil {
			return "", false, lErr
		}
		rCol, rIsCol, rErr := extractPGColumnRef(ae.GetRexpr(), tableName)
		if rErr != nil {
			return "", false, rErr
		}
		if lIsCol && rIsCol {
			return "", false, fmt.Errorf("%w: column-to-column comparisons are forbidden in dml_single_tx", ErrPlanRejected)
		}
		var colName string
		var constNode *pg.Node
		if lIsCol {
			colName = lCol
			constNode = ae.GetRexpr()
		} else if rIsCol {
			colName = rCol
			constNode = ae.GetLexpr()
			opStr = flippedOp
		} else {
			return "", false, fmt.Errorf("%w: constant-only comparisons and tautologies are forbidden in WHERE", ErrPlanRejected)
		}
		lit, err := renderPGConstNode(constNode)
		if err != nil {
			return "", false, fmt.Errorf("%w: WHERE comparison value must be a deterministic constant literal", ErrPlanRejected)
		}
		if lit == "NULL" {
			return "", false, fmt.Errorf("%w: use IS NULL / IS NOT NULL instead of = NULL", ErrPlanRejected)
		}
		*refCols = append(*refCols, colName)

		isBoundedPK := false
		if inTopAndSpine && pkCol != "" && opStr == "=" && colName == pkCol {
			if _, ok := extractPGIntLiteral(constNode); ok {
				isBoundedPK = true
			}
		}
		return fmt.Sprintf("%s %s %s", quotePGIdent(colName), opStr, lit), isBoundedPK, nil

	default:
		return "", false, fmt.Errorf("%w: unsupported PostgreSQL WHERE expression kind %v", ErrPlanRejected, ae.GetKind())
	}
}

func extractPGColumnRef(node *pg.Node, tableName string) (string, bool, error) {
	if node == nil {
		return "", false, nil
	}
	cr := node.GetColumnRef()
	if cr == nil {
		return "", false, nil
	}
	fields := cr.GetFields()
	if len(fields) == 1 {
		s := fields[0].GetString_()
		if s == nil || strings.TrimSpace(s.GetSval()) == "" {
			return "", false, fmt.Errorf("%w: unsupported column reference", ErrPlanRejected)
		}
		return s.GetSval(), true, nil
	}
	if len(fields) == 2 {
		t := fields[0].GetString_()
		c := fields[1].GetString_()
		if t == nil || c == nil || t.GetSval() != tableName {
			return "", false, fmt.Errorf("%w: column qualifier does not match target table %q", ErrPlanRejected, tableName)
		}
		return c.GetSval(), true, nil
	}
	return "", false, fmt.Errorf("%w: multi-qualified column reference is forbidden", ErrPlanRejected)
}

func extractPGExprOpName(nodes []*pg.Node) string {
	if len(nodes) != 1 {
		return ""
	}
	if s := nodes[0].GetString_(); s != nil {
		return s.GetSval()
	}
	return ""
}

func renderPGConstNode(node *pg.Node) (string, error) {
	if node == nil {
		return "", fmt.Errorf("nil node")
	}
	if ac := node.GetAConst(); ac != nil {
		if ac.GetIsnull() {
			return "NULL", nil
		}
		switch v := ac.Val.(type) {
		case *pg.A_Const_Ival:
			return strconv.FormatInt(int64(v.Ival.GetIval()), 10), nil
		case *pg.A_Const_Fval:
			fval := v.Fval.GetFval()
			if _, err := strconv.ParseFloat(fval, 64); err != nil {
				return "", fmt.Errorf("invalid numeric literal")
			}
			return fval, nil
		case *pg.A_Const_Boolval:
			if v.Boolval.GetBoolval() {
				return "TRUE", nil
			}
			return "FALSE", nil
		case *pg.A_Const_Sval:
			return quotePGStringLiteral(v.Sval.GetSval()), nil
		default:
			return "", fmt.Errorf("unsupported A_Const type")
		}
	}
	// Handle unary negative/positive numeric constants (e.g. -10 or -3.14).
	if ae := node.GetAExpr(); ae != nil && ae.GetKind() == pg.A_Expr_Kind_AEXPR_OP && ae.GetLexpr() == nil {
		op := extractPGExprOpName(ae.GetName())
		if op != "-" && op != "+" {
			return "", fmt.Errorf("unsupported unary operator %q", op)
		}
		ac := ae.GetRexpr().GetAConst()
		if ac == nil {
			return "", fmt.Errorf("unary operator allowed only on numeric literal")
		}
		switch v := ac.Val.(type) {
		case *pg.A_Const_Ival:
			if op == "-" {
				return "-" + strconv.FormatInt(int64(v.Ival.GetIval()), 10), nil
			}
			return strconv.FormatInt(int64(v.Ival.GetIval()), 10), nil
		case *pg.A_Const_Fval:
			fval := v.Fval.GetFval()
			if _, err := strconv.ParseFloat(fval, 64); err != nil {
				return "", fmt.Errorf("invalid numeric literal")
			}
			if op == "-" {
				return "-" + fval, nil
			}
			return fval, nil
		default:
			return "", fmt.Errorf("unary operator allowed only on numeric literal")
		}
	}
	return "", fmt.Errorf("non-constant expression %T", node.Node)
}

func extractPGIntLiteral(node *pg.Node) (*big.Int, bool) {
	if node == nil {
		return nil, false
	}
	if ac := node.GetAConst(); ac != nil && !ac.GetIsnull() {
		switch v := ac.Val.(type) {
		case *pg.A_Const_Ival:
			return big.NewInt(int64(v.Ival.GetIval())), true
		case *pg.A_Const_Fval:
			// Large 64-bit integers outside int32 are parsed by libpg_query as Fval!
			if !strings.ContainsAny(v.Fval.GetFval(), ".eE") {
				n, ok := new(big.Int).SetString(v.Fval.GetFval(), 10)
				return n, ok
			}
		}
		return nil, false
	}
	if ae := node.GetAExpr(); ae != nil && ae.GetKind() == pg.A_Expr_Kind_AEXPR_OP && ae.GetLexpr() == nil {
		op := extractPGExprOpName(ae.GetName())
		if op != "-" && op != "+" {
			return nil, false
		}
		n, ok := extractPGIntLiteral(ae.GetRexpr())
		if !ok {
			return nil, false
		}
		if op == "-" {
			n.Neg(n)
		}
		return n, true
	}
	return nil, false
}
