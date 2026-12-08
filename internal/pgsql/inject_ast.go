package pgsql

import (
	"fmt"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// checkInternalNames rejects user-visible names inside the reserved internal
// namespace — output names, CTE names, and FROM aliases alike.
func (in *injector) checkInternalNames(sel *pg.SelectStmt) {
	bad := func(name string) bool { return strings.HasPrefix(name, internalPrefix) }
	for _, t := range sel.GetTargetList() {
		if rt := t.GetResTarget(); rt != nil && bad(rt.GetName()) {
			in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: reserved internal column name", ErrNotReadOnly)}
			return
		}
	}
	if wc := sel.GetWithClause(); wc != nil {
		for _, n := range wc.GetCtes() {
			if c := n.GetCommonTableExpr(); c != nil && bad(c.GetCtename()) {
				in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: reserved internal CTE name", ErrNotReadOnly)}
				return
			}
		}
	}
	var walkItems func(n *pg.Node)
	walkItems = func(n *pg.Node) {
		if in.err != nil || n == nil {
			return
		}
		if bad(aliasOf(n)) {
			in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: reserved internal alias", ErrNotReadOnly)}
			return
		}
		// An unaliased relation's effective RTE alias is its relname.
		if rv := n.GetRangeVar(); rv != nil && rv.GetAlias() == nil && bad(rv.GetRelname()) {
			in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: reserved internal alias", ErrNotReadOnly)}
			return
		}
		if j := n.GetJoinExpr(); j != nil {
			walkItems(j.GetLarg())
			walkItems(j.GetRarg())
		}
	}
	for _, f := range sel.GetFromClause() {
		walkItems(f)
	}
}

// containsQualifiedRef reports whether an expression references a qualified
// (alias.name) column — i.e. an inner-scope RTE name the D layer cannot see.
func containsQualifiedRef(n *pg.Node) bool {
	found := false
	walkTree(msgOf(n), func(_ *walkCtx, m protoreflect.Message) bool {
		if found {
			return false
		}
		if cr, ok := m.Interface().(*pg.ColumnRef); ok && len(cr.GetFields()) >= 2 && !hasStar(cr.GetFields()) {
			found = true
			return false
		}
		return true
	})
	return found
}

// ---------- node builders & small helpers ----------

func strNode(s string) *pg.Node {
	return &pg.Node{Node: &pg.Node_String_{String_: &pg.String{Sval: s}}}
}

func intConst(n int64) *pg.Node {
	return &pg.Node{Node: &pg.Node_AConst{AConst: &pg.A_Const{
		Val: &pg.A_Const_Ival{Ival: &pg.Integer{Ival: int32(n)}},
	}}}
}

func intConst32(n int32) *pg.Node {
	return &pg.Node{Node: &pg.Node_AConst{AConst: &pg.A_Const{
		Val: &pg.A_Const_Ival{Ival: &pg.Integer{Ival: n}},
	}}}
}

func boolConst(b bool) *pg.Node {
	return &pg.Node{Node: &pg.Node_AConst{AConst: &pg.A_Const{
		Val: &pg.A_Const_Boolval{Boolval: &pg.Boolean{Boolval: b}},
	}}}
}

// colRefNode builds a ColumnRef; col "*" yields the x.* form.
func colRefNode(names ...string) *pg.Node {
	f := make([]*pg.Node, 0, len(names))
	for _, n := range names {
		if n == "*" {
			f = append(f, &pg.Node{Node: &pg.Node_AStar{AStar: &pg.A_Star{}}})
		} else {
			f = append(f, strNode(n))
		}
	}
	return &pg.Node{Node: &pg.Node_ColumnRef{ColumnRef: &pg.ColumnRef{Fields: f}}}
}

// targetNode builds `expr` or `expr AS name`.
func targetNode(val *pg.Node, name string) *pg.Node {
	rt := &pg.ResTarget{Val: val}
	if name != "" {
		rt.Name = name
	}
	return &pg.Node{Node: &pg.Node_ResTarget{ResTarget: rt}}
}

func hasStar(fields []*pg.Node) bool {
	for _, f := range fields {
		if f.GetAStar() != nil {
			return true
		}
	}
	return false
}

// starQualifierName returns the qualifier of `x.*` — "" for multi-part
// (schema.table.*) qualifiers, which can only address real relations.
func starQualifierName(fields []*pg.Node) string {
	if len(fields) != 2 {
		return ""
	}
	if s := fields[0].GetString_(); s != nil {
		return s.GetSval()
	}
	return ""
}

func aliasOf(n *pg.Node) string {
	if n == nil {
		return ""
	}
	switch v := n.GetNode().(type) {
	case *pg.Node_RangeVar:
		if a := v.RangeVar.GetAlias(); a != nil {
			return a.GetAliasname()
		}
	case *pg.Node_RangeSubselect:
		if a := v.RangeSubselect.GetAlias(); a != nil {
			return a.GetAliasname()
		}
	case *pg.Node_RangeFunction:
		if a := v.RangeFunction.GetAlias(); a != nil {
			return a.GetAliasname()
		}
	case *pg.Node_RangeTableFunc:
		if a := v.RangeTableFunc.GetAlias(); a != nil {
			return a.GetAliasname()
		}
	}
	return ""
}

func aliasName(a *pg.Alias) string {
	if a == nil {
		return ""
	}
	return a.GetAliasname()
}

func hasWitnessCols(l *itemLayout) bool {
	if l == nil {
		return false
	}
	for _, c := range l.cols {
		if c.witness {
			return true
		}
	}
	return false
}

func ordinalConst(n *pg.Node) (int64, bool) {
	if n == nil {
		return 0, false
	}
	if ac := n.GetAConst(); ac != nil {
		if iv := ac.GetIval(); iv != nil {
			return int64(iv.GetIval()), true
		}
	}
	return 0, false
}

// protoEqualIgnoringLocations compares two expression nodes ignoring every
// location scalar — ORDER BY keys must match a target expression's
// structure, not its byte position.
func protoEqualIgnoringLocations(a, b *pg.Node) bool {
	ca, ok1 := proto.Clone(a).(*pg.Node)
	cb, ok2 := proto.Clone(b).(*pg.Node)
	if !ok1 || !ok2 {
		return false
	}
	zeroLocations(msgOf(ca))
	zeroLocations(msgOf(cb))
	return proto.Equal(ca, cb)
}

func zeroLocations(m protoreflect.Message) {
	if m == nil || !m.IsValid() {
		return
	}
	md := m.Descriptor()
	for i := 0; i < md.Fields().Len(); i++ {
		fd := md.Fields().Get(i)
		switch fd.Name() {
		case "location", "stmt_location", "stmt_len", "expr_location", "expr_len":
			// Position metadata differs between the SELECT target and its
			// ORDER BY twin — clear, don't skip: a set field still compares.
			m.Clear(fd)
			continue
		}
		if fd.Kind() != protoreflect.MessageKind {
			continue
		}
		if fd.IsList() {
			l := m.Get(fd).List()
			for j := 0; j < l.Len(); j++ {
				zeroLocations(l.Get(j).Message())
			}
		} else if m.Has(fd) {
			zeroLocations(m.Get(fd).Message())
		}
	}
}
