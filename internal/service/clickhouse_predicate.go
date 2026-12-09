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
		return "", ErrQueryValidationFailed
	}
	switch n := expr.(type) {
	case *ast.ParamExprList: // One parenthesized predicate.
		if n.ColumnArgList == nil {
			return p.compile(chSingleItem(n.Items), depth+1)
		}
	case *ast.BinaryOperation:
		if n.HasGlobal || n.HasNot {
			return "", ErrQueryValidationFailed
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
				return "", ErrQueryValidationFailed
			}
			if _, err := p.checkRawColumn(col); err != nil {
				return "", err
			}
			bound := make([]string, 0, len(list.Items.Items))
			for _, rawItem := range list.Items.Items {
				ce, ok := rawItem.(*ast.ColumnExpr)
				if !ok || ce.Alias != nil {
					return "", ErrQueryValidationFailed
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
	return "", ErrQueryValidationFailed
}

func (p chPredicate) checkRawColumn(col string) (string, error) {
	if col == "" || p.aggAliases[col] {
		return "", ErrQueryValidationFailed
	}
	typ := p.types[col]
	if typ == "" || p.modes[col] != model.ResultDisclosureRawCopyAllowed {
		return "", ErrQueryDisclosureBlocked
	}
	return typ, nil
}

func (p chPredicate) bind(col string, literal ast.Expr) (string, error) {
	if len(p.params) >= 32 {
		return "", ErrQueryValidationFailed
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
			return "", ErrQueryValidationFailed
		}
		text = v.Literal
	case *ast.StringLiteral:
		if strings.ContainsAny(v.Literal, "\\\r\n\x00") {
			return "", ErrQueryValidationFailed
		}
		text = strings.ReplaceAll(v.Literal, "''", "'")
		quoted = true
	default:
		return "", ErrQueryValidationFailed
	}
	expr, value, err := chFilterValue(name, typ, text, quoted)
	if err != nil {
		return "", err
	}
	p.params[name] = value
	return expr, nil
}
