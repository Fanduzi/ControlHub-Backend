// Package service resolves result-column provenance from guarded SQL projections.
package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"
)

var (
	errProjectionUnsupported   = errors.New("query projection cannot be resolved")
	errProjectionUnknownColumn = errors.New("unknown column")
)

// UnknownColumnError reports a query column reference that does not exist on
// the inspected target table schema.
type UnknownColumnError struct {
	Table  string
	Column string
}

func (e *UnknownColumnError) Error() string {
	if e == nil {
		return errProjectionUnknownColumn.Error()
	}
	return fmt.Sprintf("unknown column %q on table %q", e.Column, e.Table)
}

func (e *UnknownColumnError) Unwrap() error {
	return errProjectionUnknownColumn
}

// ColumnProvenance identifies the source table column for a projected column.
type ColumnProvenance struct {
	OutputName           string // name as it appears in the result set
	SourceDatabase       string
	SourceSchema         string // canonical schema segment of the policy key; '' for MySQL/TiDB
	SourceObject         string // table name
	SourceColumn         string
	ExpandedFromWildcard bool // true when resolved via wildcard * expansion from table metadata
}

// ProjectionPlan is the resolved list of column provenances from a SELECT,
// along with any columns referenced in non-projection clauses (WHERE, GROUP BY,
// HAVING, ORDER BY) that must carry a raw_copy_allowed disclosure policy.
type ProjectionPlan struct {
	Columns       []ColumnProvenance
	ClauseColumns []ColumnProvenance
}

type projectionSource struct {
	database string
	object   string
	alias    string
}

type executeProjectionInput struct {
	dsn      string
	database string
	guarded  GuardedQuery
}

type relatedRecordProjectionInput struct {
	dsn               string
	database          string
	object            string
	referencedColumns []string
}

// resolveExecuteProjection resolves only direct column projections from the
// original statement that the query guard approved.
func resolveExecuteProjection(ctx context.Context, inspector QuerySchemaInspector, input executeProjectionInput) (ProjectionPlan, error) {
	parser, err := sqlparser.New(sqlparser.Options{})
	if err != nil {
		return ProjectionPlan{}, fmt.Errorf("construct SQL parser: %w", err)
	}

	statement, err := parser.Parse(input.guarded.OriginalStatement)
	if err != nil {
		return ProjectionPlan{}, fmt.Errorf("%w: parse statement: %v", errProjectionUnsupported, err)
	}
	selectStatement, ok := statement.(*sqlparser.Select)
	if !ok {
		// Non-SELECT statements (SHOW, DESCRIBE, EXPLAIN, etc.) do not project
		// user table column values; no disclosure governance is needed.
		return ProjectionPlan{}, nil
	}
	if isNoTableProjection(selectStatement, input.guarded.OriginalStatement) {
		// Pure literal-only no-FROM SELECT projections (e.g., SELECT 1,
		// SELECT 'text', SELECT NULL) are intrinsically safe: they carry
		// no table data to govern. Return columns with raw_copy_allowed.
		// Non-literal expressions (functions, operators, subqueries, etc.)
		// are rejected as unsupported.
		return resolveLiteralOnlyProjection(selectStatement)
	}

	source, err := resolveProjectionSource(selectStatement, input.database)
	if err != nil {
		return ProjectionPlan{}, err
	}
	detail, err := inspector.GetObjectDetails(ctx, input.dsn, source.database, source.object, "table")
	if err != nil {
		return ProjectionPlan{}, fmt.Errorf("inspect projection source: %w", err)
	}
	if detail == nil {
		return ProjectionPlan{}, fmt.Errorf("%w: source metadata is missing", errProjectionUnsupported)
	}

	columns := projectionColumnNames(detail.Columns)
	aliasToColumns := make(map[string][]string, len(selectStatement.SelectExprs.Exprs))
	plan := ProjectionPlan{Columns: make([]ColumnProvenance, 0, len(selectStatement.SelectExprs.Exprs))}
	for _, expression := range selectStatement.SelectExprs.Exprs {
		switch expr := expression.(type) {
		case *sqlparser.StarExpr:
			if !matchesProjectionSource(expr.TableName, source) {
				return ProjectionPlan{}, fmt.Errorf("%w: %s", errProjectionUnsupported, sqlparser.String(expr))
			}
			for _, column := range detail.Columns {
				prov := source.provenance(column.Name, column.Name)
				prov.ExpandedFromWildcard = true
				plan.Columns = append(plan.Columns, prov)
			}
		case *sqlparser.AliasedExpr:
			column, ok := expr.Expr.(*sqlparser.ColName)
			if !ok || !matchesProjectionSource(column.Qualifier, source) {
				return ProjectionPlan{}, fmt.Errorf("%w: %s", errProjectionUnsupported, sqlparser.String(expr))
			}
			sourceColumn, exists := columns[strings.ToLower(column.Name.String())]
			if !exists {
				if detail.Truncated {
					return ProjectionPlan{}, fmt.Errorf("%w: column unresolved on truncated metadata", errProjectionUnsupported)
				}
				return ProjectionPlan{}, &UnknownColumnError{Table: source.object, Column: column.Name.String()}
			}
			outputName := column.Name.String()
			if !expr.As.IsEmpty() {
				outputName = expr.As.String()
				lowerAlias := strings.ToLower(outputName)
				aliasToColumns[lowerAlias] = append(aliasToColumns[lowerAlias], sourceColumn)
			}
			plan.Columns = append(plan.Columns, source.provenance(outputName, sourceColumn))
		default:
			return ProjectionPlan{}, fmt.Errorf("%w: %s", errProjectionUnsupported, sqlparser.String(expression))
		}
	}
	clauseCols, err := collectClauseColumns(selectStatement, source, columns, aliasToColumns, plan.Columns, detail.Truncated)
	if err != nil {
		return ProjectionPlan{}, err
	}
	plan.ClauseColumns = clauseCols
	return plan, nil
}

func collectClauseColumns(
	stmt *sqlparser.Select,
	source projectionSource,
	columns map[string]string,
	aliasToColumns map[string][]string,
	projected []ColumnProvenance,
	truncated bool,
) ([]ColumnProvenance, error) {
	seen := make(map[string]struct{})
	var refs []ColumnProvenance
	record := func(sourceColumn string) {
		key := strings.ToLower(sourceColumn)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		refs = append(refs, source.provenance(sourceColumn, sourceColumn))
	}

	walkClause := func(node sqlparser.SQLNode, allowAlias bool) error {
		if node == nil {
			return nil
		}
		return sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
			switch v := n.(type) {
			case *sqlparser.Subquery:
				return false, fmt.Errorf("%w: subquery in clause is not supported", errProjectionUnsupported)
			case *sqlparser.ColName:
				if !matchesProjectionSource(v.Qualifier, source) {
					return false, fmt.Errorf("%w: unqualified or foreign clause column %s", errProjectionUnsupported, sqlparser.String(v))
				}
				lower := strings.ToLower(v.Name.String())
				matched := false
				if sourceColumn, ok := columns[lower]; ok {
					record(sourceColumn)
					matched = true
				}
				if allowAlias && v.Qualifier.IsEmpty() {
					if aliasedCols, ok := aliasToColumns[lower]; ok {
						for _, sourceColumn := range aliasedCols {
							record(sourceColumn)
						}
						matched = true
					}
				}
				if matched {
					return true, nil
				}
				if truncated {
					return false, fmt.Errorf("%w: clause column unresolved on truncated metadata", errProjectionUnsupported)
				}
				return false, &UnknownColumnError{Table: source.object, Column: v.Name.String()}
			}
			return true, nil
		}, node)
	}

	recordOrdinal := func(expr sqlparser.Expr) error {
		lit, ok := expr.(*sqlparser.Literal)
		if !ok || lit.Type != sqlparser.IntVal {
			return nil
		}
		idx, err := strconv.Atoi(lit.Val)
		if err != nil || idx < 1 || idx > len(projected) {
			return fmt.Errorf("%w: invalid ordinal position %s", errProjectionUnsupported, lit.Val)
		}
		if col := projected[idx-1]; col.SourceColumn != "" {
			record(col.SourceColumn)
		}
		return nil
	}

	if stmt.Where != nil {
		if err := walkClause(stmt.Where, false); err != nil {
			return nil, err
		}
	}
	if stmt.GroupBy != nil {
		for _, expr := range stmt.GroupBy.Exprs {
			if err := recordOrdinal(expr); err != nil {
				return nil, err
			}
		}
		if err := walkClause(stmt.GroupBy, true); err != nil {
			return nil, err
		}
	}
	if stmt.Having != nil {
		if err := walkClause(stmt.Having, true); err != nil {
			return nil, err
		}
	}
	if len(stmt.OrderBy) > 0 {
		for _, order := range stmt.OrderBy {
			if err := recordOrdinal(order.Expr); err != nil {
				return nil, err
			}
		}
		if err := walkClause(stmt.OrderBy, true); err != nil {
			return nil, err
		}
	}
	if len(stmt.Windows) > 0 {
		if err := walkClause(stmt.Windows, false); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

// resolveRelatedRecordProjection resolves the server-generated SELECT * for a
// referenced table after verifying every referenced FK column exists.
func resolveRelatedRecordProjection(ctx context.Context, inspector QuerySchemaInspector, input relatedRecordProjectionInput) (ProjectionPlan, error) {
	detail, err := inspector.GetObjectDetails(ctx, input.dsn, input.database, input.object, "table")
	if err != nil {
		return ProjectionPlan{}, fmt.Errorf("inspect related-record source: %w", err)
	}
	if detail == nil {
		return ProjectionPlan{}, fmt.Errorf("%w: related-record metadata is missing", errProjectionUnsupported)
	}

	columns := projectionColumnNames(detail.Columns)
	plan := ProjectionPlan{Columns: make([]ColumnProvenance, 0, len(input.referencedColumns))}
	for _, requestedColumn := range input.referencedColumns {
		column, exists := columns[strings.ToLower(requestedColumn)]
		if !exists {
			if detail.Truncated {
				return ProjectionPlan{}, fmt.Errorf("%w: related-record column unresolved on truncated metadata", errProjectionUnsupported)
			}
			return ProjectionPlan{}, &UnknownColumnError{Table: input.object, Column: requestedColumn}
		}
		plan.Columns = append(plan.Columns, ColumnProvenance{
			OutputName:     column,
			SourceDatabase: input.database,
			SourceObject:   input.object,
			SourceColumn:   column,
		})
	}
	return plan, nil
}

// isNoTableProjection reports whether the SELECT projects no real table
// column values — either it has no FROM clause or its only source is the
// "dual" pseudo-table the parser synthesizes for FROM-less SELECTs (e.g.
// SELECT 1). This is the strict syntactic boundary: SELECT 1, SELECT 'text',
// SELECT NULL are intrinsically safe. SELECT 1 FROM dual (explicit dual),
// aliases, and qualified variants are NOT exempt and must be rejected before
// SQL execution.
func isNoTableProjection(statement *sqlparser.Select, originalStatement string) bool {
	if len(statement.From) == 0 {
		return true
	}
	if len(statement.From) != 1 {
		return false
	}
	tableExpression, ok := statement.From[0].(*sqlparser.AliasedTableExpr)
	if !ok {
		return false
	}
	table, ok := tableExpression.Expr.(sqlparser.TableName)
	if !ok {
		return false
	}
	if !table.Qualifier.IsEmpty() || !strings.EqualFold(table.Name.String(), "dual") {
		return false
	}
	// The parser synthesizes "dual" for FROM-less SELECTs. Check if the
	// original statement explicitly contains "FROM dual" to distinguish
	// parser-synthesized dual from explicit dual.
	return !containsExplicitDual(originalStatement)
}

// resolveLiteralOnlyProjection validates that every SELECT expression is an
// AST literal node (with optional alias) and returns a plan where each column
// is marked raw_copy_allowed. Non-literal expressions cause
// errProjectionUnsupported. Rejects WHERE, HAVING, CTEs, GROUP BY, ORDER BY,
// LIMIT, and subqueries to prevent blind exfiltration through predicates.
func resolveLiteralOnlyProjection(statement *sqlparser.Select) (ProjectionPlan, error) {
	if statement.Where != nil {
		return ProjectionPlan{}, fmt.Errorf("%w: WHERE clause in literal SELECT", errProjectionUnsupported)
	}
	if statement.Having != nil {
		return ProjectionPlan{}, fmt.Errorf("%w: HAVING clause in literal SELECT", errProjectionUnsupported)
	}
	if statement.With != nil {
		return ProjectionPlan{}, fmt.Errorf("%w: CTE in literal SELECT", errProjectionUnsupported)
	}
	if statement.GroupBy != nil {
		return ProjectionPlan{}, fmt.Errorf("%w: GROUP BY in literal SELECT", errProjectionUnsupported)
	}
	if len(statement.OrderBy) > 0 {
		return ProjectionPlan{}, fmt.Errorf("%w: ORDER BY in literal SELECT", errProjectionUnsupported)
	}
	if statement.Limit != nil {
		return ProjectionPlan{}, fmt.Errorf("%w: LIMIT in literal SELECT", errProjectionUnsupported)
	}
	plan := ProjectionPlan{Columns: make([]ColumnProvenance, 0, len(statement.SelectExprs.Exprs))}
	for i, expression := range statement.SelectExprs.Exprs {
		aliased, ok := expression.(*sqlparser.AliasedExpr)
		if !ok {
			return ProjectionPlan{}, fmt.Errorf("%w: non-aliased expression in literal SELECT", errProjectionUnsupported)
		}
		if !isLiteralExpr(aliased.Expr) {
			return ProjectionPlan{}, fmt.Errorf("%w: non-literal expression in literal SELECT", errProjectionUnsupported)
		}
		outputName := fmt.Sprintf("column_%d", i+1)
		if !aliased.As.IsEmpty() {
			outputName = aliased.As.String()
		}
		plan.Columns = append(plan.Columns, ColumnProvenance{
			OutputName: outputName,
		})
	}
	return plan, nil
}

// isLiteralExpr reports whether expr is a safe SQL literal: integer, string,
// decimal, float, hex, bit, date/time/timestamp, NULL, or bool. Functions,
// operators, column references, subqueries, variables, and all other
// expressions return false.
func isLiteralExpr(expr sqlparser.Expr) bool {
	switch expr.(type) {
	case *sqlparser.Literal:
		return true
	case *sqlparser.NullVal:
		return true
	case *sqlparser.BoolVal:
		return true
	default:
		return false
	}
}

func resolveProjectionSource(statement *sqlparser.Select, defaultDatabase string) (projectionSource, error) {
	if statement.With != nil || len(statement.From) != 1 {
		return projectionSource{}, fmt.Errorf("%w: %s", errProjectionUnsupported, sqlparser.String(statement))
	}
	tableExpression, ok := statement.From[0].(*sqlparser.AliasedTableExpr)
	if !ok {
		return projectionSource{}, fmt.Errorf("%w: %s", errProjectionUnsupported, sqlparser.String(statement.From[0]))
	}
	table, ok := tableExpression.Expr.(sqlparser.TableName)
	if !ok {
		return projectionSource{}, fmt.Errorf("%w: %s", errProjectionUnsupported, sqlparser.String(tableExpression))
	}

	database := defaultDatabase
	if !table.Qualifier.IsEmpty() {
		database = table.Qualifier.String()
	}
	return projectionSource{
		database: database,
		object:   table.Name.String(),
		alias:    tableExpression.As.String(),
	}, nil
}

func (s projectionSource) provenance(outputName, sourceColumn string) ColumnProvenance {
	return ColumnProvenance{
		OutputName:     outputName,
		SourceDatabase: s.database,
		SourceObject:   s.object,
		SourceColumn:   sourceColumn,
	}
}

// containsExplicitDual checks if the original SQL statement explicitly
// contains "FROM dual" (case-insensitive), properly handling SQL comments.
// This distinguishes parser-synthesized dual (from FROM-less SELECTs) from
// explicit dual in the source.
func containsExplicitDual(stmt string) bool {
	// Strip SQL comments first, then check for FROM dual
	stripped := stripSQLComments(stmt)
	upper := strings.ToUpper(strings.TrimSpace(stripped))

	// Check if the statement contains FROM followed by DUAL
	// This handles "SELECT 1 FROM dual", "SELECT 1 AS n FROM dual", etc.
	// But not "SELECT 1" (parser-synthesized dual)
	words := strings.Fields(upper)
	for i, word := range words {
		if word == "FROM" && i+1 < len(words) && words[i+1] == "DUAL" {
			return true
		}
	}
	return false
}

// stripSQLComments removes SQL comments from a statement. It handles:
// - Line comments: -- ... \n
// - Block comments: /* ... */
// - Preserves quoted strings and identifiers
func stripSQLComments(stmt string) string {
	var result strings.Builder
	i := 0
	n := len(stmt)

	for i < n {
		// Handle line comments
		if i+1 < n && stmt[i] == '-' && stmt[i+1] == '-' {
			// Skip until end of line
			for i < n && stmt[i] != '\n' {
				i++
			}
			continue
		}

		// Handle block comments
		if i+1 < n && stmt[i] == '/' && stmt[i+1] == '*' {
			i += 2
			// Skip until */
			for i+1 < n {
				if stmt[i] == '*' && stmt[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}

		// Handle quoted strings (preserve them)
		if stmt[i] == '\'' || stmt[i] == '"' {
			quote := stmt[i]
			result.WriteByte(stmt[i])
			i++
			for i < n && stmt[i] != quote {
				if stmt[i] == '\\' && i+1 < n {
					result.WriteByte(stmt[i])
					i++
				}
				result.WriteByte(stmt[i])
				i++
			}
			if i < n {
				result.WriteByte(stmt[i])
				i++
			}
			continue
		}

		// Handle backtick-quoted identifiers
		if stmt[i] == '`' {
			result.WriteByte(stmt[i])
			i++
			for i < n && stmt[i] != '`' {
				result.WriteByte(stmt[i])
				i++
			}
			if i < n {
				result.WriteByte(stmt[i])
				i++
			}
			continue
		}

		result.WriteByte(stmt[i])
		i++
	}

	return result.String()
}

func matchesProjectionSource(qualifier sqlparser.TableName, source projectionSource) bool {
	if qualifier.Name.IsEmpty() && qualifier.Qualifier.IsEmpty() {
		return true
	}
	if qualifier.Qualifier.IsEmpty() && source.alias != "" && strings.EqualFold(qualifier.Name.String(), source.alias) {
		return true
	}
	if !strings.EqualFold(qualifier.Name.String(), source.object) {
		return false
	}
	return qualifier.Qualifier.IsEmpty() || strings.EqualFold(qualifier.Qualifier.String(), source.database)
}

func projectionColumnNames(columns []ColumnSummary) map[string]string {
	byName := make(map[string]string, len(columns))
	for _, column := range columns {
		byName[strings.ToLower(column.Name)] = column.Name
	}
	return byName
}
