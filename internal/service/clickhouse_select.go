package service

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	ast "github.com/AfterShip/clickhouse-sql-parser/parser"
)

// chAggregate is one governed ClickHouse aggregate select item.
type chAggregate struct {
	fn    string // canonical: "count", "sum", "min", "max", "avg", "uniqExact"
	col   string // empty for "count"; source column identifier otherwise
	alias string
}

func (a chAggregate) sqlExpr() string {
	if a.fn == "count" {
		return "count()"
	}
	return a.fn + "(src.`" + a.col + "`)"
}

// The dialect parser owns syntax. This plan retains only the worksheet operations
// for which we can bind every source column. We never execute the input or serialize
// an arbitrary AST subtree back to SQL.
type chSelect struct {
	template   *chTemplate
	table      string
	columns    []string
	aggregates map[string]chAggregate
	group      string
	order      string
	where      ast.Expr
	descending bool
	limit      uint64
	hasLimit   bool
}

func chValidationError(reason string) error {
	return fmt.Errorf("%w: %s", ErrQueryValidationFailed, reason)
}

func isCHWildcardExpr(expr ast.Expr) bool {
	if id, ok := expr.(*ast.Ident); ok && id != nil && id.Name == "*" {
		return true
	}
	if col, ok := expr.(*ast.ColumnExpr); ok && col != nil {
		return isCHWildcardExpr(col.Expr)
	}
	return false
}

func parseCHSelect(statement string) (chSelect, error) {
	var q chSelect
	statements, err := ast.NewParser(statement).ParseStmts()
	if err != nil {
		return q, chValidationError("invalid ClickHouse SELECT syntax")
	}
	if len(statements) != 1 {
		return q, chValidationError("only a single SELECT statement is allowed")
	}
	s, ok := statements[0].(*ast.SelectQuery)
	if !ok {
		return q, chValidationError("only single-table SELECT statements are supported")
	}
	if s.From == nil {
		return q, chValidationError("FROM table clause is required")
	}
	if len(s.SelectItems) == 0 || len(s.SelectItems) > 8 {
		return q, chValidationError("SELECT must specify between 1 and 8 explicit columns or aggregates")
	}
	// Fail closed on clauses that add sources, change cardinality, or change target settings.
	if s.InnerQuery != nil || s.With != nil || s.Top != nil || s.HasDistinct || s.DistinctOn != nil ||
		s.Window != nil || s.Prewhere != nil || s.WithTotal || s.Having != nil || s.LimitBy != nil ||
		s.Settings != nil || s.Format != nil || s.UnionAll != nil || s.UnionDistinct != nil || s.Except != nil || s.Intersect != nil {
		return q, chValidationError("unsupported ClickHouse clause (WITH, DISTINCT, PREWHERE, HAVING, WINDOW, LIMIT BY, SETTINGS, FORMAT, and set operations are not allowed)")
	}
	source, ok := s.From.Expr.(*ast.JoinTableExpr)
	if !ok || source.Table == nil || source.HasFinal || source.SampleRatio != nil || source.Table.HasFinal || source.Table.Alias != nil {
		return q, chValidationError("FROM must reference a single approved table without JOIN, FINAL, SAMPLE, or alias")
	}
	table, ok := source.Table.Expr.(*ast.TableIdentifier)
	if !ok || table.Table == nil {
		return q, chValidationError("FROM must reference a single approved table name")
	}
	if table.Database != nil {
		return q, chValidationError("omit database prefix in FROM and use the bare approved table name")
	}
	if !chIdentifier.MatchString(table.Table.Name) {
		return q, chValidationError("FROM table name contains unsupported characters")
	}
	q.table = table.Table.Name
	for _, item := range s.SelectItems {
		if len(item.Modifiers) != 0 {
			return q, chValidationError("SELECT item modifiers are not supported")
		}
		if isCHWildcardExpr(item.Expr) {
			return q, chValidationError("SELECT * is forbidden; specify explicit approved columns")
		}
		var name string
		if agg, ok, err := chParseAggregate(item.Expr, item.Alias); err != nil {
			return q, err
		} else if ok {
			if q.aggregates == nil {
				q.aggregates = make(map[string]chAggregate)
			}
			name = agg.alias
			q.aggregates[name] = agg
		} else {
			if item.Alias != nil {
				return q, chValidationError("column aliases are only supported on aggregate expressions")
			}
			name = chColumnName(item.Expr)
		}
		if name == "" {
			return q, chValidationError("SELECT items must be bare approved columns or supported aggregates (count, sum, min, max, avg, uniqExact)")
		}
		if slices.Contains(q.columns, name) {
			return q, chValidationError("duplicate column or alias in SELECT list")
		}
		q.columns = append(q.columns, name)
	}
	if s.Where != nil {
		q.where = s.Where.Expr
	}
	if g := s.GroupBy; g != nil {
		if g.AggregateType != "" || g.WithCube || g.WithRollup || g.WithTotals {
			return q, chValidationError("GROUP BY modifiers (WITH CUBE, WITH ROLLUP, WITH TOTALS) are not supported")
		}
		list, ok := g.Expr.(*ast.ColumnExprList)
		if !ok {
			return q, chValidationError("GROUP BY must reference a single selected non-aggregate column")
		}
		q.group = chColumnName(chSingleItem(list))
		if q.group == "" || len(q.aggregates) == 0 || !slices.Contains(q.columns, q.group) {
			return q, chValidationError("GROUP BY requires a single selected non-aggregate column paired with at least one aggregate")
		}
		if _, isAgg := q.aggregates[q.group]; isAgg {
			return q, chValidationError("GROUP BY cannot reference an aggregate alias")
		}
	}
	if len(q.aggregates) > 0 {
		for _, name := range q.columns {
			if _, isAgg := q.aggregates[name]; isAgg {
				continue
			}
			if q.group != "" && name == q.group {
				continue
			}
			return q, chValidationError("non-aggregate columns in SELECT must appear in GROUP BY when using aggregates")
		}
	}
	if o := s.OrderBy; o != nil {
		if len(o.Items) != 1 || o.Interpolate != nil {
			return q, chValidationError("ORDER BY supports a single selected column or aggregate without INTERPOLATE")
		}
		item, ok := o.Items[0].(*ast.OrderExpr)
		if !ok || item.Fill != nil || item.Alias != nil {
			return q, chValidationError("ORDER BY modifiers (WITH FILL or aliases) are not supported")
		}
		q.order = chColumnName(item.Expr)
		if q.order == "" || !slices.Contains(q.columns, q.order) {
			return q, chValidationError("ORDER BY must reference a column or aggregate alias present in SELECT")
		}
		switch item.Direction {
		case ast.OrderDirectionAsc, ast.OrderDirectionNone:
		case ast.OrderDirectionDesc:
			q.descending = true
		default:
			return q, chValidationError("unsupported ORDER BY direction")
		}
	}
	if l := s.Limit; l != nil {
		if l.Offset != nil {
			return q, chValidationError("OFFSET is not allowed in ClickHouse SQL; use pagination controls instead")
		}
		n, ok := l.Limit.(*ast.NumberLiteral)
		if !ok || n.Base != 10 {
			return q, chValidationError("LIMIT must be a non-negative base-10 integer")
		}
		q.limit, err = strconv.ParseUint(n.Literal, 10, 64)
		if err != nil {
			return q, chValidationError("LIMIT must be a valid non-negative integer")
		}
		q.hasLimit = true
	}
	return q, nil
}

func chColumnName(expr ast.Expr) string {
	id, ok := expr.(*ast.Ident)
	if !ok || id == nil || !chIdentifier.MatchString(id.Name) {
		return ""
	}
	return id.Name
}

func chSingleItem(list *ast.ColumnExprList) ast.Expr {
	if list == nil || list.HasDistinct || len(list.Items) != 1 {
		return nil
	}
	col, ok := list.Items[0].(*ast.ColumnExpr)
	if !ok || col.Alias != nil {
		return nil
	}
	return col.Expr
}

func chParseAggregate(expr ast.Expr, aliasExpr *ast.Ident) (chAggregate, bool, error) {
	f, ok := expr.(*ast.FunctionExpr)
	if !ok {
		return chAggregate{}, false, nil
	}
	if f.Name == nil || f.Params == nil || f.Params.ColumnArgList != nil {
		return chAggregate{}, false, chValidationError("unsupported function call syntax in governed ClickHouse query")
	}
	args := f.Params.Items
	if args == nil {
		return chAggregate{}, false, chValidationError("unsupported function call arguments in governed ClickHouse query")
	}
	if args.HasDistinct {
		return chAggregate{}, false, chValidationError("DISTINCT inside aggregate functions is not supported")
	}
	var agg chAggregate
	switch strings.ToLower(f.Name.Name) {
	case "count":
		if len(args.Items) != 0 {
			star, ok := chSingleItem(args).(*ast.Ident)
			if !ok || star.Name != "*" || star.QuoteType != 0 {
				return chAggregate{}, false, chValidationError("count() accepts no arguments or *")
			}
		}
		agg.fn = "count"
		agg.alias = "count"
	case "sum", "min", "max", "avg", "uniqexact":
		col := chColumnName(chSingleItem(args))
		if col == "" {
			return chAggregate{}, false, chValidationError("aggregate functions require a single bare column identifier")
		}
		agg.fn = strings.ToLower(f.Name.Name)
		if agg.fn == "uniqexact" {
			agg.fn = "uniqExact"
		}
		agg.col = col
		agg.alias = agg.fn + "_" + col
	default:
		if chIdentifier.MatchString(f.Name.Name) && len(f.Name.Name) <= 64 {
			return chAggregate{}, false, chValidationError(fmt.Sprintf("function %s() is not allowed in governed ClickHouse queries (supported: count, sum, min, max, avg, uniqExact)", f.Name.Name))
		}
		return chAggregate{}, false, chValidationError("function is not allowed in governed ClickHouse queries (supported: count, sum, min, max, avg, uniqExact)")
	}
	if aliasExpr != nil {
		agg.alias = chColumnName(aliasExpr)
	}
	if agg.alias == "" || !chIdentifier.MatchString(agg.alias) {
		return chAggregate{}, false, chValidationError("aggregate alias must be a valid identifier")
	}
	return agg, true, nil
}
