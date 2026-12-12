package sqllint

import (
	"math/big"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	"vitess.io/vitess/go/vt/sqlparser"
)

type triVal int8

const (
	tvUnknown triVal = iota
	tvFalse
	tvTrue
)

func triNot(v triVal) triVal {
	switch v {
	case tvTrue:
		return tvFalse
	case tvFalse:
		return tvTrue
	default:
		return tvUnknown
	}
}

func triAnd(a, b triVal) triVal {
	if a == tvFalse || b == tvFalse {
		return tvFalse
	}
	if a == tvTrue && b == tvTrue {
		return tvTrue
	}
	return tvUnknown
}

func triOr(a, b triVal) triVal {
	if a == tvTrue || b == tvTrue {
		return tvTrue
	}
	if a == tvFalse && b == tvFalse {
		return tvFalse
	}
	return tvUnknown
}

type constKind int8

const (
	constNone constKind = iota
	constNum
	constStr
	constBool
)

type constVal struct {
	kind constKind
	num  *big.Rat
	str  string
	b    bool
}

func parseRat(s string) (*big.Rat, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	return r, ok
}

func compareConst(op string, left, right constVal) triVal {
	if left.kind == constNone || right.kind == constNone {
		return tvUnknown
	}
	var cmpRes int
	switch {
	case left.kind == constNum && right.kind == constNum:
		cmpRes = left.num.Cmp(right.num)
	case left.kind == constStr && right.kind == constStr:
		cmpRes = strings.Compare(left.str, right.str)
	case left.kind == constBool && right.kind == constBool:
		switch {
		case left.b == right.b:
			cmpRes = 0
		case !left.b && right.b:
			cmpRes = -1
		default:
			cmpRes = 1
		}
	default:
		return tvUnknown
	}

	var matched bool
	switch op {
	case "=", "<=>":
		matched = cmpRes == 0
	case "!=", "<>":
		matched = cmpRes != 0
	case "<":
		matched = cmpRes < 0
	case "<=":
		matched = cmpRes <= 0
	case ">":
		matched = cmpRes > 0
	case ">=":
		matched = cmpRes >= 0
	default:
		return tvUnknown
	}
	if matched {
		return tvTrue
	}
	return tvFalse
}

// isMySQLTautology evaluates a MySQL WHERE predicate via three-valued Boolean
// constant folding. Returns true strictly when the predicate provably evaluates
// to TRUE regardless of column values (e.g., 1=1, status='x' OR 1=1, NOT (1=2),
// col = col), and false for restrictive conjunctions like status='active' AND 1=1.
func isMySQLTautology(expr sqlparser.Expr) bool {
	return evalMySQLPred(expr) == tvTrue
}

func evalMySQLPred(expr sqlparser.Expr) triVal {
	if expr == nil {
		return tvUnknown
	}
	switch e := expr.(type) {
	case *sqlparser.AndExpr:
		return triAnd(evalMySQLPred(e.Left), evalMySQLPred(e.Right))
	case *sqlparser.OrExpr:
		return triOr(evalMySQLPred(e.Left), evalMySQLPred(e.Right))
	case *sqlparser.NotExpr:
		return triNot(evalMySQLPred(e.Expr))
	case *sqlparser.IsExpr:
		switch e.Right {
		case sqlparser.IsTrueOp:
			return evalMySQLPred(e.Left)
		case sqlparser.IsNotTrueOp:
			return triNot(evalMySQLPred(e.Left))
		case sqlparser.IsFalseOp:
			return triNot(evalMySQLPred(e.Left))
		case sqlparser.IsNotFalseOp:
			return evalMySQLPred(e.Left)
		case sqlparser.IsNotNullOp:
			if _, isNull := e.Left.(*sqlparser.NullVal); isNull {
				return tvFalse
			}
			if evalMySQLConst(e.Left).kind != constNone {
				return tvTrue
			}
			return tvUnknown
		case sqlparser.IsNullOp:
			if _, isNull := e.Left.(*sqlparser.NullVal); isNull {
				return tvTrue
			}
			if evalMySQLConst(e.Left).kind != constNone {
				return tvFalse
			}
			return tvUnknown
		default:
			return tvUnknown
		}
	case sqlparser.BoolVal:
		if e {
			return tvTrue
		}
		return tvFalse
	case *sqlparser.Literal:
		if e.Type == sqlparser.IntVal || e.Type == sqlparser.FloatVal || e.Type == sqlparser.DecimalVal {
			if r, ok := parseRat(e.Val); ok {
				if r.Sign() != 0 {
					return tvTrue
				}
				return tvFalse
			}
		}
		return tvUnknown
	case *sqlparser.ComparisonExpr:
		op := e.Operator.ToString()
		if e.Operator == sqlparser.InOp || e.Operator == sqlparser.NotInOp {
			lv := evalMySQLConst(e.Left)
			if lv.kind == constNone {
				return tvUnknown
			}
			if tuple, ok := e.Right.(sqlparser.ValTuple); ok && len(tuple) > 0 {
				allKnownDiff := true
				for _, item := range tuple {
					rv := evalMySQLConst(item)
					cmp := compareConst("=", lv, rv)
					if cmp == tvTrue {
						if e.Operator == sqlparser.InOp {
							return tvTrue
						}
						return tvFalse
					}
					if cmp != tvFalse {
						allKnownDiff = false
					}
				}
				if e.Operator == sqlparser.NotInOp && allKnownDiff {
					return tvTrue
				}
				if e.Operator == sqlparser.InOp && allKnownDiff {
					return tvFalse
				}
			}
			return tvUnknown
		}
		if lc, okL := e.Left.(*sqlparser.ColName); okL {
			if rc, okR := e.Right.(*sqlparser.ColName); okR && sameMySQLCol(lc, rc) {
				if op == "=" || op == "<=>" || op == ">=" || op == "<=" {
					return tvTrue
				}
				if op == "!=" || op == "<>" || op == "<" || op == ">" {
					return tvFalse
				}
			}
		}
		return compareConst(op, evalMySQLConst(e.Left), evalMySQLConst(e.Right))
	default:
		if c := evalMySQLConst(expr); c.kind == constNum {
			if c.num.Sign() != 0 {
				return tvTrue
			}
			return tvFalse
		} else if c.kind == constBool {
			if c.b {
				return tvTrue
			}
			return tvFalse
		}
		return tvUnknown
	}
}

func sameMySQLCol(a, b *sqlparser.ColName) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Name.String(), b.Name.String()) &&
		strings.EqualFold(a.Qualifier.Name.String(), b.Qualifier.Name.String()) &&
		strings.EqualFold(a.Qualifier.Qualifier.String(), b.Qualifier.Qualifier.String())
}

func evalMySQLConst(expr sqlparser.Expr) constVal {
	if expr == nil {
		return constVal{}
	}
	switch e := expr.(type) {
	case sqlparser.BoolVal:
		return constVal{kind: constBool, b: bool(e)}
	case *sqlparser.Literal:
		switch e.Type {
		case sqlparser.IntVal, sqlparser.FloatVal, sqlparser.DecimalVal:
			if r, ok := parseRat(e.Val); ok {
				return constVal{kind: constNum, num: r}
			}
		case sqlparser.StrVal:
			return constVal{kind: constStr, str: e.Val}
		}
	case *sqlparser.UnaryExpr:
		v := evalMySQLConst(e.Expr)
		if v.kind == constNum {
			switch e.Operator {
			case sqlparser.UMinusOp:
				return constVal{kind: constNum, num: new(big.Rat).Neg(v.num)}
			case sqlparser.UPlusOp:
				return v
			}
		}
	case *sqlparser.BinaryExpr:
		lv := evalMySQLConst(e.Left)
		rv := evalMySQLConst(e.Right)
		if lv.kind == constNum && rv.kind == constNum {
			switch e.Operator {
			case sqlparser.PlusOp:
				return constVal{kind: constNum, num: new(big.Rat).Add(lv.num, rv.num)}
			case sqlparser.MinusOp:
				return constVal{kind: constNum, num: new(big.Rat).Sub(lv.num, rv.num)}
			case sqlparser.MultOp:
				return constVal{kind: constNum, num: new(big.Rat).Mul(lv.num, rv.num)}
			case sqlparser.DivOp:
				if rv.num.Sign() != 0 {
					return constVal{kind: constNum, num: new(big.Rat).Quo(lv.num, rv.num)}
				}
			}
		}
	}
	return constVal{}
}

// isPGTautology evaluates a PostgreSQL WHERE predicate via three-valued Boolean
// constant folding.
func isPGTautology(node *pg.Node) bool {
	return evalPGPred(node) == tvTrue
}

func evalPGPred(node *pg.Node) triVal {
	if node == nil {
		return tvUnknown
	}
	if be := node.GetBoolExpr(); be != nil {
		args := be.GetArgs()
		switch be.GetBoolop() {
		case pg.BoolExprType_AND_EXPR:
			acc := tvTrue
			for _, a := range args {
				acc = triAnd(acc, evalPGPred(a))
			}
			return acc
		case pg.BoolExprType_OR_EXPR:
			acc := tvFalse
			for _, a := range args {
				acc = triOr(acc, evalPGPred(a))
			}
			return acc
		case pg.BoolExprType_NOT_EXPR:
			if len(args) == 1 {
				return triNot(evalPGPred(args[0]))
			}
		}
		return tvUnknown
	}
	if bt := node.GetBooleanTest(); bt != nil {
		inner := evalPGPred(bt.GetArg())
		switch bt.GetBooltesttype() {
		case pg.BoolTestType_IS_TRUE:
			return inner
		case pg.BoolTestType_IS_NOT_TRUE:
			return triNot(inner)
		case pg.BoolTestType_IS_FALSE:
			return triNot(inner)
		case pg.BoolTestType_IS_NOT_FALSE:
			return inner
		default:
			return tvUnknown
		}
	}
	if nt := node.GetNullTest(); nt != nil {
		arg := nt.GetArg()
		isNullLit := arg.GetAConst() != nil && arg.GetAConst().GetIsnull()
		isNonNullConst := evalPGConst(arg).kind != constNone
		switch nt.GetNulltesttype() {
		case pg.NullTestType_IS_NOT_NULL:
			if isNullLit {
				return tvFalse
			}
			if isNonNullConst {
				return tvTrue
			}
		case pg.NullTestType_IS_NULL:
			if isNullLit {
				return tvTrue
			}
			if isNonNullConst {
				return tvFalse
			}
		}
		return tvUnknown
	}
	if ae := node.GetAExpr(); ae != nil {
		op := pgOpName(ae.GetName())
		switch ae.GetKind() {
		case pg.A_Expr_Kind_AEXPR_OP:
			if lCol, okL := pgColKey(ae.GetLexpr()); okL {
				if rCol, okR := pgColKey(ae.GetRexpr()); okR && lCol == rCol {
					if op == "=" || op == ">=" || op == "<=" {
						return tvTrue
					}
					if op == "<>" || op == "!=" || op == "<" || op == ">" {
						return tvFalse
					}
				}
			}
			return compareConst(op, evalPGConst(ae.GetLexpr()), evalPGConst(ae.GetRexpr()))
		case pg.A_Expr_Kind_AEXPR_IN:
			if op == "=" || op == "<>" {
				lv := evalPGConst(ae.GetLexpr())
				if lv.kind == constNone {
					return tvUnknown
				}
				if list := ae.GetRexpr().GetList(); list != nil && len(list.GetItems()) > 0 {
					allKnownDiff := true
					for _, item := range list.GetItems() {
						cmp := compareConst("=", lv, evalPGConst(item))
						if cmp == tvTrue {
							if op == "=" {
								return tvTrue
							}
							return tvFalse
						}
						if cmp != tvFalse {
							allKnownDiff = false
						}
					}
					if op == "<>" && allKnownDiff {
						return tvTrue
					}
					if op == "=" && allKnownDiff {
						return tvFalse
					}
				}
			}
			return tvUnknown
		}
		return tvUnknown
	}
	if tc := node.GetTypeCast(); tc != nil {
		return evalPGPred(tc.GetArg())
	}
	c := evalPGConst(node)
	switch c.kind {
	case constBool:
		if c.b {
			return tvTrue
		}
		return tvFalse
	case constNum:
		if c.num.Sign() != 0 {
			return tvTrue
		}
		return tvFalse
	}
	return tvUnknown
}

func pgOpName(nodes []*pg.Node) string {
	if len(nodes) == 0 {
		return ""
	}
	if s := nodes[len(nodes)-1].GetString_(); s != nil {
		return s.GetSval()
	}
	return ""
}

func pgColKey(node *pg.Node) (string, bool) {
	cr := node.GetColumnRef()
	if cr == nil || len(cr.GetFields()) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(cr.GetFields()))
	for _, f := range cr.GetFields() {
		s := f.GetString_()
		if s == nil {
			return "", false
		}
		// Preserve exact PostgreSQL parser case: unquoted identifiers are already
		// folded to lowercase by libpg_query while quoted identifiers keep case.
		parts = append(parts, s.GetSval())
	}
	return strings.Join(parts, "."), true
}

func evalPGConst(node *pg.Node) constVal {
	if node == nil {
		return constVal{}
	}
	if ac := node.GetAConst(); ac != nil {
		if iv := ac.GetIval(); iv != nil {
			return constVal{kind: constNum, num: big.NewRat(int64(iv.GetIval()), 1)}
		}
		if fv := ac.GetFval(); fv != nil {
			if r, ok := parseRat(fv.GetFval()); ok {
				return constVal{kind: constNum, num: r}
			}
		}
		if sv := ac.GetSval(); sv != nil {
			return constVal{kind: constStr, str: sv.GetSval()}
		}
		if bv := ac.GetBoolval(); bv != nil {
			return constVal{kind: constBool, b: bv.GetBoolval()}
		}
		return constVal{}
	}
	if tc := node.GetTypeCast(); tc != nil {
		return evalPGConst(tc.GetArg())
	}
	if ae := node.GetAExpr(); ae != nil && ae.GetKind() == pg.A_Expr_Kind_AEXPR_OP {
		op := pgOpName(ae.GetName())
		if ae.GetLexpr() == nil {
			rv := evalPGConst(ae.GetRexpr())
			if rv.kind == constNum {
				if op == "-" {
					return constVal{kind: constNum, num: new(big.Rat).Neg(rv.num)}
				}
				if op == "+" {
					return rv
				}
			}
			return constVal{}
		}
		lv := evalPGConst(ae.GetLexpr())
		rv := evalPGConst(ae.GetRexpr())
		if lv.kind == constNum && rv.kind == constNum {
			switch op {
			case "+":
				return constVal{kind: constNum, num: new(big.Rat).Add(lv.num, rv.num)}
			case "-":
				return constVal{kind: constNum, num: new(big.Rat).Sub(lv.num, rv.num)}
			case "*":
				return constVal{kind: constNum, num: new(big.Rat).Mul(lv.num, rv.num)}
			case "/":
				// PostgreSQL integer division truncates toward zero (e.g. 1 / 2 == 0)
				// while numeric/float division keeps fractions; return unknown so
				// dialect division semantics never emit false-positive tautologies.
				return constVal{}
			}
		}
	}
	return constVal{}
}
