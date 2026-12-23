package service

import (
	"strconv"
	"strings"

	ast "github.com/AfterShip/clickhouse-sql-parser/parser"
	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/fan/controlhub/internal/model"
)

type chPredicate struct {
	types      map[string]string
	modes      map[string]model.ResultDisclosureMode
	params     ch.Parameters
	aggAliases map[string]bool
	template   *chTemplate
}

func (p chPredicate) compile(expr ast.Expr, depth int) (string, error) {
	if depth > 32 {
		return "", chValidationError("WHERE predicate nesting exceeds maximum depth")
	}
	switch n := expr.(type) {
	case *ast.ParamExprList: // One parenthesized predicate.
		if n.ColumnArgList == nil {
			return p.compile(chSingleItem(n.Items), depth+1)
		}
	case *ast.BinaryOperation:
		if n.HasGlobal || n.HasNot {
			return "", chValidationError("GLOBAL and NOT prefix operators are not supported in WHERE predicates")
		}
		switch op := strings.ToUpper(string(n.Operation)); op {
		case "AND", "OR":
			left, err := p.compile(n.LeftExpr, depth+1)
			if err != nil {
				return "", err
			}
			right, err := p.compile(n.RightExpr, depth+1)
			if err != nil {
				return "", err
			}
			return "(" + left + " " + op + " " + right + ")", nil
		case "=", "==", "!=", "<>", "<", "<=", ">", ">=":
			col := chColumnName(n.LeftExpr)
			value, err := p.bind(col, n.RightExpr)
			if err != nil {
				return "", err
			}
			return "src.`" + col + "` " + op + " " + value, nil
		case "IN", "NOT IN":
			col := chColumnName(n.LeftExpr)
			list, ok := n.RightExpr.(*ast.ParamExprList)
			if !ok || list.ColumnArgList != nil || list.Items == nil || list.Items.HasDistinct || len(list.Items.Items) == 0 {
				return "", chValidationError("IN / NOT IN predicates require a non-empty list of literal values")
			}
			if _, err := p.checkRawColumn(col); err != nil {
				return "", err
			}
			bound := make([]string, 0, len(list.Items.Items))
			for _, rawItem := range list.Items.Items {
				ce, ok := rawItem.(*ast.ColumnExpr)
				if !ok || ce.Alias != nil {
					return "", chValidationError("IN / NOT IN list items must be plain literal values")
				}
				value, err := p.bind(col, ce.Expr)
				if err != nil {
					return "", err
				}
				bound = append(bound, value)
			}
			return "src.`" + col + "` " + op + " (" + strings.Join(bound, ",") + ")", nil
		}
	case *ast.IsNullExpr:
		col := chColumnName(n.Expr)
		if _, err := p.checkRawColumn(col); err != nil {
			return "", err
		}
		return "src.`" + col + "` IS NULL", nil
	case *ast.IsNotNullExpr:
		col := chColumnName(n.Expr)
		if _, err := p.checkRawColumn(col); err != nil {
			return "", err
		}
		return "src.`" + col + "` IS NOT NULL", nil
	case *ast.BetweenClause:
		col := chColumnName(n.Expr)
		low, err := p.bind(col, n.Between)
		if err != nil {
			return "", err
		}
		high, err := p.bind(col, n.And)
		if err != nil {
			return "", err
		}
		op := " BETWEEN "
		if n.Not {
			op = " NOT BETWEEN "
		}
		return "(src.`" + col + "`" + op + low + " AND " + high + ")", nil
	}
	return "", chValidationError("unsupported expression in WHERE clause")
}

func (p chPredicate) checkRawColumn(col string) (string, error) {
	if col == "" || p.aggAliases[col] {
		return "", chValidationError("WHERE predicates must reference bare approved columns (not aggregate aliases)")
	}
	typ := p.types[col]
	if typ == "" || p.modes[col] != model.ResultDisclosureRawCopyAllowed {
		return "", ErrQueryDisclosureBlocked
	}
	return typ, nil
}

func (p chPredicate) bind(col string, literal ast.Expr) (string, error) {
	if len(p.params) >= 32 {
		return "", chValidationError("WHERE clause exceeds the maximum of 32 bound filter values")
	}
	typ, err := p.checkRawColumn(col)
	if err != nil {
		return "", err
	}
	name := "worksheet_value"
	if len(p.params) > 0 {
		name += strconv.Itoa(len(p.params) + 1)
	}
	if marker, ok := literal.(*ast.QueryParam); ok {
		expr, value, err := p.template.bind(marker, name, typ)
		if err != nil {
			return "", err
		}
		p.params[name] = value
		return expr, nil
	}
	var text string
	var quoted bool
	switch v := literal.(type) {
	case *ast.NumberLiteral:
		if v.Base != 10 {
			return "", chValidationError("numeric filter literals must be base-10")
		}
		text = v.Literal
	case *ast.StringLiteral:
		if strings.ContainsAny(v.Literal, "\\\r\n\x00") {
			return "", chValidationError("string filter literals must not contain backslashes, newlines, or NUL bytes")
		}
		text = strings.ReplaceAll(v.Literal, "''", "'")
		quoted = true
	default:
		return "", chValidationError("WHERE predicates must compare approved columns against literal values")
	}
	expr, value, err := chFilterValue(name, typ, text, quoted)
	if err != nil {
		return "", err
	}
	p.params[name] = value
	return expr, nil
}
