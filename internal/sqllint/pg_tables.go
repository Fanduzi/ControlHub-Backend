package sqllint

import (
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func synthesizePGFilteredSelect(rel *pg.RangeVar, where *pg.Node) (string, bool) {
	if rel == nil || where == nil || strings.TrimSpace(rel.GetRelname()) == "" {
		return "", false
	}
	pr := &pg.ParseResult{
		Stmts: []*pg.RawStmt{{
			Stmt: &pg.Node{
				Node: &pg.Node_SelectStmt{
					SelectStmt: &pg.SelectStmt{
						TargetList: []*pg.Node{{
							Node: &pg.Node_ResTarget{
								ResTarget: &pg.ResTarget{
									Val: &pg.Node{
										Node: &pg.Node_AConst{
											AConst: &pg.A_Const{
												Val: &pg.A_Const_Ival{Ival: &pg.Integer{Ival: 1}},
											},
										},
									},
								},
							},
						}},
						FromClause: []*pg.Node{{
							Node: &pg.Node_RangeVar{RangeVar: rel},
						}},
						WhereClause: where,
					},
				},
			},
		}},
	}
	deparsed, err := pgquery.Deparse(pr)
	if err != nil || strings.TrimSpace(deparsed) == "" {
		return "", false
	}
	return deparsed, true
}

func inspectPGCommonFuncs(tree *pg.ParseResult, idx int) []Finding {
	var findings []Finding
	walkProtoMessages(tree.ProtoReflect(), func(m protoreflect.Message) {
		if fc, ok := m.Interface().(*pg.FuncCall); ok {
			parts := fc.GetFuncname()
			if len(parts) == 0 {
				return
			}
			if s := parts[len(parts)-1].GetString_(); s != nil {
				name := strings.ToLower(s.GetSval())
				if pgRCEFuncs[name] {
					findings = append(findings, Finding{
						RuleCode:       RuleRCEFileExfil,
						Severity:       SeverityCritical,
						Category:       CategorySecurity,
						StatementIndex: idx,
						Message:        "PostgreSQL function " + name + "() accesses server files or remote hosts",
						Suggestion:     "Remove server-side file I/O and dblink function calls.",
					})
				}
			}
		}
	})
	return findings
}

func collectPGTables(root *pg.Node, idx int) []TableRef {
	if root == nil {
		return nil
	}
	return collectPGNodeTables(root, idx, nil)
}

func clonePGCTESet(parent map[string]bool) map[string]bool {
	next := make(map[string]bool, len(parent))
	for k, v := range parent {
		next[k] = v
	}
	return next
}

func collectPGWithTables(wc *pg.WithClause, idx int, parentCTEs map[string]bool) ([]TableRef, map[string]bool) {
	if wc == nil {
		return nil, parentCTEs
	}
	ctes := clonePGCTESet(parentCTEs)
	if wc.GetRecursive() {
		for _, n := range wc.GetCtes() {
			if cte := n.GetCommonTableExpr(); cte != nil && strings.TrimSpace(cte.GetCtename()) != "" {
				ctes[cte.GetCtename()] = true
			}
		}
	}
	var refs []TableRef
	for _, n := range wc.GetCtes() {
		cte := n.GetCommonTableExpr()
		if cte == nil {
			continue
		}
		if cte.GetCtequery() != nil {
			refs = append(refs, collectPGNodeTables(cte.GetCtequery(), idx, ctes)...)
		}
		if name := strings.TrimSpace(cte.GetCtename()); name != "" {
			ctes[name] = true
		}
	}
	return refs, ctes
}

func appendPGRangeVar(refs []TableRef, rv *pg.RangeVar, idx int, ctes map[string]bool, mutating, expectsExisting bool) []TableRef {
	if rv == nil {
		return refs
	}
	name := strings.TrimSpace(rv.GetRelname())
	if name == "" {
		return refs
	}
	schema := strings.TrimSpace(rv.GetSchemaname())
	if schema == "" && ctes[name] {
		return refs
	}
	return append(refs, TableRef{
		Schema:          schema,
		Table:           name,
		StmtIndex:       idx,
		Mutating:        mutating,
		ExpectsExisting: expectsExisting,
	})
}

func collectPGNodeTables(node *pg.Node, idx int, parentCTEs map[string]bool) []TableRef {
	if node == nil {
		return nil
	}
	switch n := node.Node.(type) {
	case *pg.Node_SelectStmt:
		s := n.SelectStmt
		refs, ctes := collectPGWithTables(s.GetWithClause(), idx, parentCTEs)
		if s.GetIntoClause() != nil && s.GetIntoClause().GetRel() != nil {
			refs = appendPGRangeVar(refs, s.GetIntoClause().GetRel(), idx, nil, true, false)
		}
		for _, f := range s.GetFromClause() {
			refs = append(refs, collectPGFromItemTables(f, idx, ctes)...)
		}
		refs = append(refs, collectPGSublinkTables(s.GetTargetList(), idx, ctes)...)
		refs = append(refs, collectPGSublinkNodeTables(s.GetWhereClause(), idx, ctes)...)
		refs = append(refs, collectPGSublinkTables(s.GetGroupClause(), idx, ctes)...)
		refs = append(refs, collectPGSublinkNodeTables(s.GetHavingClause(), idx, ctes)...)
		refs = append(refs, collectPGSublinkTables(s.GetSortClause(), idx, ctes)...)
		if s.GetLarg() != nil {
			refs = append(refs, collectPGNodeTables(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetLarg()}}, idx, ctes)...)
		}
		if s.GetRarg() != nil {
			refs = append(refs, collectPGNodeTables(&pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: s.GetRarg()}}, idx, ctes)...)
		}
		return refs

	case *pg.Node_UpdateStmt:
		u := n.UpdateStmt
		refs, ctes := collectPGWithTables(u.GetWithClause(), idx, parentCTEs)
		refs = appendPGRangeVar(refs, u.GetRelation(), idx, ctes, true, true)
		for _, f := range u.GetFromClause() {
			refs = append(refs, collectPGFromItemTables(f, idx, ctes)...)
		}
		refs = append(refs, collectPGSublinkNodeTables(u.GetWhereClause(), idx, ctes)...)
		refs = append(refs, collectPGSublinkTables(u.GetTargetList(), idx, ctes)...)
		return refs

	case *pg.Node_DeleteStmt:
		d := n.DeleteStmt
		refs, ctes := collectPGWithTables(d.GetWithClause(), idx, parentCTEs)
		refs = appendPGRangeVar(refs, d.GetRelation(), idx, ctes, true, true)
		for _, f := range d.GetUsingClause() {
			refs = append(refs, collectPGFromItemTables(f, idx, ctes)...)
		}
		refs = append(refs, collectPGSublinkNodeTables(d.GetWhereClause(), idx, ctes)...)
		return refs

	case *pg.Node_InsertStmt:
		ins := n.InsertStmt
		refs, ctes := collectPGWithTables(ins.GetWithClause(), idx, parentCTEs)
		refs = appendPGRangeVar(refs, ins.GetRelation(), idx, ctes, true, true)
		refs = append(refs, collectPGNodeTables(ins.GetSelectStmt(), idx, ctes)...)
		return refs

	case *pg.Node_MergeStmt:
		m := n.MergeStmt
		refs, ctes := collectPGWithTables(m.GetWithClause(), idx, parentCTEs)
		refs = appendPGRangeVar(refs, m.GetRelation(), idx, ctes, true, true)
		refs = append(refs, collectPGFromItemTables(m.GetSourceRelation(), idx, ctes)...)
		refs = append(refs, collectPGSublinkNodeTables(m.GetJoinCondition(), idx, ctes)...)
		return refs

	case *pg.Node_CreateStmt:
		return appendPGRangeVar(nil, n.CreateStmt.GetRelation(), idx, nil, true, false)

	case *pg.Node_CreateTableAsStmt:
		var refs []TableRef
		if n.CreateTableAsStmt.GetInto() != nil && n.CreateTableAsStmt.GetInto().GetRel() != nil {
			refs = appendPGRangeVar(refs, n.CreateTableAsStmt.GetInto().GetRel(), idx, nil, true, false)
		}
		if n.CreateTableAsStmt.GetQuery() != nil {
			refs = append(refs, collectPGNodeTables(n.CreateTableAsStmt.GetQuery(), idx, parentCTEs)...)
		}
		return refs

	case *pg.Node_AlterTableStmt:
		return appendPGRangeVar(nil, n.AlterTableStmt.GetRelation(), idx, nil, true, true)

	case *pg.Node_IndexStmt:
		return appendPGRangeVar(nil, n.IndexStmt.GetRelation(), idx, nil, true, true)

	case *pg.Node_TruncateStmt:
		var refs []TableRef
		for _, relNode := range n.TruncateStmt.GetRelations() {
			refs = appendPGRangeVar(refs, relNode.GetRangeVar(), idx, nil, true, true)
		}
		return refs

	case *pg.Node_DropStmt:
		if n.DropStmt.GetRemoveType() == pg.ObjectType_OBJECT_TABLE {
			return appendPGDropTables(nil, n.DropStmt, idx)
		}
		return nil

	case *pg.Node_VacuumStmt:
		var refs []TableRef
		for _, relNode := range n.VacuumStmt.GetRels() {
			if vr := relNode.GetVacuumRelation(); vr != nil {
				refs = appendPGRangeVar(refs, vr.GetRelation(), idx, nil, true, true)
			}
		}
		return refs

	case *pg.Node_ClusterStmt:
		return appendPGRangeVar(nil, n.ClusterStmt.GetRelation(), idx, nil, true, true)

	case *pg.Node_ReindexStmt:
		return appendPGRangeVar(nil, n.ReindexStmt.GetRelation(), idx, nil, true, true)

	case *pg.Node_CopyStmt:
		var refs []TableRef
		if n.CopyStmt.GetRelation() != nil {
			refs = appendPGRangeVar(refs, n.CopyStmt.GetRelation(), idx, nil, n.CopyStmt.GetIsFrom(), true)
		}
		if n.CopyStmt.GetQuery() != nil {
			refs = append(refs, collectPGNodeTables(n.CopyStmt.GetQuery(), idx, parentCTEs)...)
		}
		return refs

	case *pg.Node_ExplainStmt:
		return collectPGNodeTables(n.ExplainStmt.GetQuery(), idx, parentCTEs)

	case *pg.Node_RuleStmt:
		refs := appendPGRangeVar(nil, n.RuleStmt.GetRelation(), idx, nil, true, true)
		for _, act := range n.RuleStmt.GetActions() {
			refs = append(refs, collectPGNodeTables(act, idx, parentCTEs)...)
		}
		return refs

	case *pg.Node_ViewStmt:
		return collectPGNodeTables(n.ViewStmt.GetQuery(), idx, parentCTEs)

	default:
		return nil
	}
}

func collectPGFromItemTables(node *pg.Node, idx int, ctes map[string]bool) []TableRef {
	if node == nil {
		return nil
	}
	switch n := node.Node.(type) {
	case *pg.Node_RangeVar:
		return appendPGRangeVar(nil, n.RangeVar, idx, ctes, false, true)
	case *pg.Node_JoinExpr:
		refs := collectPGFromItemTables(n.JoinExpr.GetLarg(), idx, ctes)
		refs = append(refs, collectPGFromItemTables(n.JoinExpr.GetRarg(), idx, ctes)...)
		refs = append(refs, collectPGSublinkNodeTables(n.JoinExpr.GetQuals(), idx, ctes)...)
		return refs
	case *pg.Node_RangeSubselect:
		return collectPGNodeTables(n.RangeSubselect.GetSubquery(), idx, ctes)
	default:
		return nil
	}
}

func collectPGSublinkTables(nodes []*pg.Node, idx int, ctes map[string]bool) []TableRef {
	var refs []TableRef
	for _, n := range nodes {
		refs = append(refs, collectPGSublinkNodeTables(n, idx, ctes)...)
	}
	return refs
}

func collectPGSublinkNodeTables(node *pg.Node, idx int, ctes map[string]bool) []TableRef {
	if node == nil {
		return nil
	}
	var refs []TableRef
	walkProtoMessagesStop(node.ProtoReflect(), func(m protoreflect.Message) bool {
		if sl, ok := m.Interface().(*pg.SubLink); ok {
			// Inspect Testexpr under the current CTE scope, and delegate Subselect
			// exclusively to collectPGNodeTables so nested WITH scopes are never
			// re-visited under outer CTE scopes.
			if sl.GetTestexpr() != nil {
				refs = append(refs, collectPGSublinkNodeTables(sl.GetTestexpr(), idx, ctes)...)
			}
			if sl.GetSubselect() != nil {
				refs = append(refs, collectPGNodeTables(sl.GetSubselect(), idx, ctes)...)
			}
			return false
		}
		return true
	})
	return refs
}

func appendPGDropTables(refs []TableRef, drop *pg.DropStmt, idx int) []TableRef {
	for _, obj := range drop.GetObjects() {
		list := obj.GetList()
		if list == nil || len(list.GetItems()) == 0 {
			continue
		}
		var parts []string
		for _, it := range list.GetItems() {
			if s := it.GetString_(); s != nil {
				parts = append(parts, strings.TrimSpace(s.GetSval()))
			}
		}
		switch len(parts) {
		case 1:
			if parts[0] != "" {
				refs = append(refs, TableRef{Table: parts[0], StmtIndex: idx, Mutating: true, ExpectsExisting: true})
			}
		case 2:
			if parts[1] != "" {
				refs = append(refs, TableRef{Schema: parts[0], Table: parts[1], StmtIndex: idx, Mutating: true, ExpectsExisting: true})
			}
		case 3:
			if parts[2] != "" {
				refs = append(refs, TableRef{Schema: parts[1], Table: parts[2], StmtIndex: idx, Mutating: true, ExpectsExisting: true})
			}
		}
	}
	return refs
}

func pgDefElemString(de *pg.DefElem) string {
	if de == nil || de.GetArg() == nil {
		return ""
	}
	if s := de.GetArg().GetString_(); s != nil {
		return s.GetSval()
	}
	return ""
}

func pgDefElemBool(de *pg.DefElem) bool {
	if de == nil || de.GetArg() == nil {
		return false
	}
	if b := de.GetArg().GetBoolean(); b != nil {
		return b.GetBoolval()
	}
	if iv := de.GetArg().GetInteger(); iv != nil {
		return iv.GetIval() != 0
	}
	if s := de.GetArg().GetString_(); s != nil {
		switch strings.ToLower(strings.TrimSpace(s.GetSval())) {
		case "true", "on", "1", "yes":
			return true
		}
	}
	return false
}

// pgDefElemBoolDefaultTrue evaluates PostgreSQL DefElem flags whose bare form
// omits Arg to signify TRUE (e.g. VACUUM (FULL), REINDEX (CONCURRENTLY),
// EXPLAIN (ANALYZE)), while explicitly honoring (FULL FALSE) / (CONCURRENTLY FALSE).
func pgDefElemBoolDefaultTrue(de *pg.DefElem) bool {
	if de == nil {
		return false
	}
	if de.GetArg() == nil {
		return true
	}
	return pgDefElemBool(de)
}

func walkProtoMessages(m protoreflect.Message, fn func(protoreflect.Message)) {
	walkProtoMessagesStop(m, func(msg protoreflect.Message) bool {
		fn(msg)
		return true
	})
}

func walkProtoMessagesStop(m protoreflect.Message, fn func(protoreflect.Message) bool) {
	if !m.IsValid() {
		return
	}
	if !fn(m) {
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.IsList() {
			if fd.Kind() == protoreflect.MessageKind {
				list := v.List()
				for i := 0; i < list.Len(); i++ {
					walkProtoMessagesStop(list.Get(i).Message(), fn)
				}
			}
			return true
		}
		if fd.Kind() == protoreflect.MessageKind {
			walkProtoMessagesStop(v.Message(), fn)
		}
		return true
	})
}
