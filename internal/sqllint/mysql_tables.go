package sqllint

import (
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"
)

func cloneCTESet(parent map[string]bool, w *sqlparser.With) map[string]bool {
	next := make(map[string]bool, len(parent))
	for k, v := range parent {
		next[k] = v
	}
	if w != nil {
		for _, cte := range w.CTEs {
			if cte != nil {
				name := strings.ToLower(strings.TrimSpace(cte.ID.String()))
				if name != "" {
					next[name] = true
				}
			}
		}
	}
	return next
}

func collectMySQLWithRefs(w *sqlparser.With, idx int, parentCTEs map[string]bool) ([]TableRef, map[string]bool) {
	if w == nil {
		return nil, parentCTEs
	}
	var refs []TableRef
	ctes := cloneCTESet(parentCTEs, nil)
	if w.Recursive {
		ctes = cloneCTESet(parentCTEs, w)
	}
	for _, cte := range w.CTEs {
		if cte == nil {
			continue
		}
		if cte.Subquery != nil {
			refs = append(refs, collectMySQLTableStatementRefs(cte.Subquery, idx, ctes)...)
		}
		if name := strings.ToLower(strings.TrimSpace(cte.ID.String())); name != "" {
			ctes[name] = true
		}
	}
	return refs, ctes
}

func collectMySQLUpdateRefs(u *sqlparser.Update, idx int) []TableRef {
	if u == nil {
		return nil
	}
	refs, ctes := collectMySQLWithRefs(u.With, idx, nil)
	refs = append(refs, collectMySQLTableExprs(u.TableExprs, idx, ctes, true, true)...)
	refs = append(refs, collectMySQLSubqueries(u.Exprs, idx, ctes)...)
	refs = append(refs, collectMySQLSubqueries(u.Where, idx, ctes)...)
	return refs
}

func collectMySQLDeleteRefs(d *sqlparser.Delete, idx int) []TableRef {
	if d == nil {
		return nil
	}
	refs, ctes := collectMySQLWithRefs(d.With, idx, nil)
	refs = append(refs, collectMySQLTableExprs(d.TableExprs, idx, ctes, true, true)...)
	refs = append(refs, collectMySQLSubqueries(d.Where, idx, ctes)...)
	return refs
}

func collectMySQLInsertRefs(ins *sqlparser.Insert, idx int) []TableRef {
	if ins == nil {
		return nil
	}
	var refs []TableRef
	if ins.Table != nil {
		if tn, ok := ins.Table.Expr.(sqlparser.TableName); ok {
			refs = appendMySQLTableRef(refs, tn, idx, true, true)
		}
	}
	if ts, ok := ins.Rows.(sqlparser.TableStatement); ok {
		refs = append(refs, collectMySQLTableStatementRefs(ts, idx, nil)...)
	} else {
		refs = append(refs, collectMySQLSubqueries(ins.Rows, idx, nil)...)
	}
	return refs
}

func collectMySQLTableStatementRefs(ts sqlparser.TableStatement, idx int, parentCTEs map[string]bool) []TableRef {
	if ts == nil {
		return nil
	}
	switch s := ts.(type) {
	case *sqlparser.Select:
		refs, ctes := collectMySQLWithRefs(s.With, idx, parentCTEs)
		refs = append(refs, collectMySQLTableExprs(s.From, idx, ctes, false, true)...)
		refs = append(refs, collectMySQLSubqueries(s.SelectExprs, idx, ctes)...)
		refs = append(refs, collectMySQLSubqueries(s.Where, idx, ctes)...)
		refs = append(refs, collectMySQLSubqueries(s.Having, idx, ctes)...)
		return refs
	case *sqlparser.Union:
		refs, ctes := collectMySQLWithRefs(s.With, idx, parentCTEs)
		refs = append(refs, collectMySQLTableStatementRefs(s.Left, idx, ctes)...)
		refs = append(refs, collectMySQLTableStatementRefs(s.Right, idx, ctes)...)
		return refs
	default:
		return collectMySQLAliasedTablesOnly(ts, idx, parentCTEs, false, true)
	}
}

func collectMySQLTableExprs(exprs sqlparser.TableExprs, idx int, ctes map[string]bool, mutating, expectsExisting bool) []TableRef {
	var refs []TableRef
	for _, te := range exprs {
		refs = append(refs, collectMySQLTableExpr(te, idx, ctes, mutating, expectsExisting)...)
	}
	return refs
}

func collectMySQLTableExpr(te sqlparser.TableExpr, idx int, ctes map[string]bool, mutating, expectsExisting bool) []TableRef {
	if te == nil {
		return nil
	}
	switch n := te.(type) {
	case *sqlparser.AliasedTableExpr:
		switch inner := n.Expr.(type) {
		case sqlparser.TableName:
			if inner.Qualifier.IsEmpty() && ctes[strings.ToLower(strings.TrimSpace(inner.Name.String()))] {
				return nil
			}
			return appendMySQLTableRef(nil, inner, idx, mutating, expectsExisting)
		case *sqlparser.DerivedTable:
			return collectMySQLTableStatementRefs(inner.Select, idx, ctes)
		}
	case *sqlparser.JoinTableExpr:
		refs := collectMySQLTableExpr(n.LeftExpr, idx, ctes, mutating, expectsExisting)
		refs = append(refs, collectMySQLTableExpr(n.RightExpr, idx, ctes, mutating, expectsExisting)...)
		refs = append(refs, collectMySQLSubqueries(n.Condition.On, idx, ctes)...)
		return refs
	case *sqlparser.ParenTableExpr:
		return collectMySQLTableExprs(n.Exprs, idx, ctes, mutating, expectsExisting)
	}
	return nil
}

func collectMySQLSubqueries(node sqlparser.SQLNode, idx int, ctes map[string]bool) []TableRef {
	if node == nil {
		return nil
	}
	var refs []TableRef
	_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
		switch sub := n.(type) {
		case *sqlparser.Subquery:
			if sub.Select != nil {
				refs = append(refs, collectMySQLTableStatementRefs(sub.Select, idx, ctes)...)
			}
			return false, nil
		case *sqlparser.DerivedTable:
			if sub.Select != nil {
				refs = append(refs, collectMySQLTableStatementRefs(sub.Select, idx, ctes)...)
			}
			return false, nil
		}
		return true, nil
	}, node)
	return refs
}

func collectMySQLAliasedTablesOnly(node sqlparser.SQLNode, idx int, ctes map[string]bool, mutating, expectsExisting bool) []TableRef {
	if node == nil {
		return nil
	}
	var refs []TableRef
	_ = sqlparser.Walk(func(n sqlparser.SQLNode) (bool, error) {
		if ate, ok := n.(*sqlparser.AliasedTableExpr); ok {
			if tn, ok := ate.Expr.(sqlparser.TableName); ok {
				if !tn.Qualifier.IsEmpty() || !ctes[strings.ToLower(strings.TrimSpace(tn.Name.String()))] {
					refs = appendMySQLTableRef(refs, tn, idx, mutating, expectsExisting)
				}
			}
		}
		return true, nil
	}, node)
	return refs
}

func appendMySQLTableRef(refs []TableRef, tn sqlparser.TableName, idx int, mutating, expectsExisting bool) []TableRef {
	name := strings.TrimSpace(tn.Name.String())
	if name == "" || strings.EqualFold(name, "dual") {
		return refs
	}
	refs = append(refs, TableRef{
		Schema:          strings.TrimSpace(tn.Qualifier.String()),
		Table:           name,
		StmtIndex:       idx,
		Mutating:        mutating,
		ExpectsExisting: expectsExisting,
	})
	return refs
}
