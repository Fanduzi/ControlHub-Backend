package pgsql

import (
	"fmt"

	pg "github.com/pganalyze/pg_query_go/v6"
)

// fromItem builds one FROM element. preceding lists the FROM items already
// built in the same clause — visible to this item only under LATERAL;
// outerScope is the enclosing query level's scope, which every nested
// subquery may correlate against regardless of LATERAL.
func (in *injector) fromItem(n *pg.Node, cteLayouts map[string]*itemLayout, emit bool, preceding []*fromItemRef, outerScope *fromScope) *fromItemRef {
	if in.err != nil {
		return nil
	}
	switch v := n.GetNode().(type) {
	case *pg.Node_RangeVar:
		rv := v.RangeVar
		alias := rv.GetRelname()
		if a := rv.GetAlias(); a != nil {
			alias = a.GetAliasname()
		}
		occ, ok := in.occurrenceForNode(n)
		if !ok {
			in.err = fmt.Errorf("%w: RangeVar occurrence lacks RefID mapping", ErrEvidenceUnavailable)
			return nil
		}
		if rv.GetSchemaname() == "" && rv.GetCatalogname() == "" {
			if l, isCTE := cteLayouts[rv.GetRelname()]; isCTE {
				// Clone per reference — the same CTE may be aliased
				// differently at each FROM site, and a column alias list
				// (FROM c AS d(x,y)) renames this reference's public columns.
				cl := l
				if cn := rv.GetAlias().GetColnames(); len(cn) > 0 {
					cl = cloneLayoutRenamed(cl, cn)
				}
				it := &fromItemRef{layout: layoutWithAlias(cl, alias), alias: alias, occ: occ, node: n}
				stampRefs(it.layout, it)
				return it
			}
		}
		it := &fromItemRef{
			layout: &itemLayout{opaque: true},
			alias:  alias,
			entity: &EntityKey{Schema: rv.GetSchemaname(), Name: rv.GetRelname()},
			occ:    occ,
			node:   n,
		}
		in.leaves = append(in.leaves, occ)
		// Entity columns materialize eagerly — every downstream step (star
		// expansion, join merge, public names, DISTINCT keys) treats entity
		// layouts uniformly with derived ones.
		in.materialize(it)
		if in.err == nil {
			// FROM t AS o(x,y) renames the relation's exposed columns for
			// this reference only — clone, never touch the shared cache.
			if cn := rv.GetAlias().GetColnames(); len(cn) > 0 {
				it.layout = cloneLayoutRenamed(it.layout, cn)
			}
		}
		stampRefs(it.layout, it)
		return it
	case *pg.Node_RangeSubselect:
		sub := v.RangeSubselect
		occ := in.syntheticOccurrence(SourceDerived)
		var layout *itemLayout
		if inner := sub.GetSubquery().GetSelectStmt(); inner != nil {
			// Without LATERAL the item sees the enclosing query levels but
			// no same-level siblings; LATERAL adds the preceding FROM items.
			visible := outerScope
			if sub.GetLateral() {
				visible = buildScope(preceding)
				visible.parent = outerScope
			}
			if vl := inner.GetValuesLists(); len(vl) > 0 {
				// The VALUES select can carry its own WITH — build its
				// layouts first so inner CTE names shadow outer ones and
				// bodies still correlate against the legal outer scope.
				layouts := in.cteLayoutsFor(inner, cteLayouts, emit, visible)
				if in.err != nil {
					return nil
				}
				dr := &depResolver{
					in: in, sc: visible, layouts: layouts,
					pubExpr: map[int]*pg.Node{}, done: map[int]bool{}, active: map[int]bool{},
				}
				layout = in.valuesLayout(inner, sub.GetAlias(), dr)
				// The VALUES layer can also carry tail clauses (ORDER BY,
				// LIMIT, OFFSET). This item never passed through selectStmt,
				// so sublinks hanging off those positions still need
				// suppressed freezing — otherwise a `SELECT *` over a local
				// witness-carrying CTE would expand to include injected
				// columns. Cell sublinks were already processed through the
				// dependency path; the shared subLayouts cache makes the
				// second pass idempotent.
				in.processSublinks(inner, layouts, visible)
			} else {
				var rep *pg.SelectStmt
				rep, layout = in.selectStmt(inner, cteLayouts, emit, visible)
				if rep != inner {
					sub.Subquery.Node = &pg.Node_SelectStmt{SelectStmt: rep}
				}
			}
		}
		if in.err != nil {
			return nil
		}
		if layout == nil {
			layout = &itemLayout{opaque: true}
		}
		alias := aliasName(sub.GetAlias())
		// FROM (SELECT ...) d(x,y) renames the subquery's public output
		// positionally — witnesses keep their internal names.
		if cn := sub.GetAlias().GetColnames(); len(cn) > 0 {
			layout = cloneLayoutRenamed(layout, cn)
		}
		if alias == "" && hasWitnessCols(layout) {
			// An unaliased derived table carrying witnesses still needs a
			// referable name for `x.*` expansion and propagation columns —
			// synthesize an internal one; user text can't address it anyway.
			in.synth++
			alias = fmt.Sprintf("__chub_d%d", in.synth)
			if sub.Alias == nil {
				sub.Alias = &pg.Alias{}
			}
			sub.Alias.Aliasname = alias
		}
		it := &fromItemRef{layout: layoutWithAlias(layout, alias), alias: alias, occ: occ, node: n}
		stampRefs(it.layout, it)
		return it
	case *pg.Node_JoinExpr:
		j := v.JoinExpr
		if j.GetAlias() != nil {
			// An aliased join hides its leaf RTE names — leaf whole-row
			// witnesses can't be referenced from this layer. Wrap the
			// (unaliased) join in a derived SELECT * layer: freezing expands
			// the publics inside and the layer machinery emits each leaf
			// witness where the leaf aliases are still visible. The outer
			// query then treats `j` as an ordinary derived table.
			alias := j.GetAlias()
			j.Alias = nil
			innerSel := &pg.SelectStmt{
				Op:         pg.SetOperation_SETOP_NONE,
				TargetList: []*pg.Node{targetNode(colRefNode("*"), "")},
				FromClause: []*pg.Node{{Node: &pg.Node_JoinExpr{JoinExpr: j}}},
			}
			rep, layout := in.selectStmt(innerSel, cteLayouts, emit, outerScope)
			if in.err != nil {
				return nil
			}
			sub := &pg.RangeSubselect{
				Subquery: &pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: rep}},
				Alias:    alias,
			}
			// n keeps the derived table; the join moved inside it — never
			// reuse n inside innerSel, which would create a cycle.
			n.Node = &pg.Node_RangeSubselect{RangeSubselect: sub}
			if cn := alias.GetColnames(); len(cn) > 0 {
				layout = cloneLayoutRenamed(layout, cn)
			}
			it := &fromItemRef{layout: layoutWithAlias(layout, alias.GetAliasname()), alias: alias.GetAliasname(),
				occ: in.syntheticOccurrence(SourceDerived), node: n}
			stampRefs(it.layout, it)
			return it
		}
		left := in.fromItem(j.GetLarg(), cteLayouts, emit, preceding, outerScope)
		// A LATERAL right side sees every item the join itself follows —
		// the clause's earlier items plus the join's own left side.
		rightPreceding := append(append([]*fromItemRef(nil), preceding...), left)
		right := in.fromItem(j.GetRarg(), cteLayouts, emit, rightPreceding, outerScope)
		if in.err != nil {
			return nil
		}
		it := &fromItemRef{node: n, occ: in.syntheticOccurrence(SourceGeneratedCarrier), children: []*fromItemRef{left, right}}
		it.layout = in.joinFreezeAndLayout(j, left, right, it)
		return it
	case *pg.Node_RangeTableSample:
		// TABLESAMPLE wraps the relation; any AS alias lives on the inner
		// RangeVar itself — the sampled row type is unchanged.
		return in.fromItem(v.RangeTableSample.GetRelation(), cteLayouts, emit, preceding, outerScope)
	default:
		// RangeFunction/RangeTableFunc/VALUES etc.: no entity RangeVars
		// inside (stray ones were rejected); column set is opaque.
		it := &fromItemRef{layout: &itemLayout{opaque: true}, alias: aliasOf(n),
			occ: in.syntheticOccurrence(SourceNonEntity), node: n}
		stampRefs(it.layout, it)
		return it
	}
}

// joinFreezeAndLayout computes the merged output layout of a JOIN from its
// two child layouts — never from the raw leaf list, so nested joins keep
// their already-merged columns. When a merged column must be rendered
// explicitly (a forced `*` expansion), it is referenced through the join's
// join_using_alias — user-supplied or generated — so PostgreSQL computes
// the merged var natively: side selection, common-type coercion, typmod,
// GROUP BY legality and source FDs all stay server-side. Unforced `*` stays
// verbatim, so the common path never names the merged column at all.
func (in *injector) joinFreezeAndLayout(j *pg.JoinExpr, l, r, join *fromItemRef) *itemLayout {
	switch j.GetJointype() {
	case pg.JoinType_JOIN_SEMI, pg.JoinType_JOIN_ANTI, pg.JoinType_JOIN_RIGHT_ANTI,
		pg.JoinType_JOIN_UNIQUE_OUTER, pg.JoinType_JOIN_UNIQUE_INNER:
		// Planner-internal join kinds cannot come from user SQL — refuse to
		// guess their output layout.
		in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: semi/anti join", ErrLayoutUnfreezable)}
		return nil
	}
	needCols := j.GetIsNatural() || len(j.GetUsingClause()) > 0
	if needCols {
		in.materializeDeep(l)
		in.materializeDeep(r)
		if in.err != nil {
			return nil
		}
	}
	// Merged column set: explicit USING order, or — for NATURAL — the common
	// public columns in left order. Computed unconditionally: the layout is
	// needed for `*` expansion even when no witness conversion happens.
	var merged []string
	if j.GetIsNatural() {
		if l.layout.opaque || r.layout.opaque {
			in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: NATURAL join over opaque input", ErrLayoutUnfreezable)}
			return nil
		}
		rpub := map[string]bool{}
		for _, c := range r.layout.cols {
			if !c.witness {
				rpub[c.name] = true
			}
		}
		for _, c := range l.layout.cols {
			if !c.witness && rpub[c.name] {
				merged = append(merged, c.name)
			}
		}
		// NATURAL always freezes — injected witness columns must never
		// become join keys. A nonempty intersection becomes an explicit
		// USING (unconditionally, not just when injected columns ride
		// either side: a lateral FROM item's witness can still force `*`
		// expansion later, and the join_using_alias the merged columns
		// reference is only declarable through an explicit USING clause).
		// An empty intersection becomes ON TRUE with the jointype kept —
		// CROSS-substituting would alter outer-join null-extension.
		j.IsNatural = false
		if len(merged) == 0 {
			j.UsingClause = nil
			j.JoinUsingAlias = nil
			j.Quals = boolConst(true)
		} else {
			j.UsingClause = nil
			for _, name := range merged {
				j.UsingClause = append(j.UsingClause, strNode(name))
			}
		}
	} else {
		for _, u := range j.GetUsingClause() {
			if s := u.GetString_(); s != nil {
				merged = append(merged, s.GetSval())
			}
		}
	}
	using := map[string]bool{}
	out := &itemLayout{}
	if len(merged) > 0 {
		// Name the USING merged-column group so explicit expansion can
		// reference PostgreSQL's own merged vars — value, common-type
		// coercion and source FDs stay native instead of approximating
		// buildMergedJoinVar with side picks or COALESCE. An existing
		// user alias (`USING(x) AS u`) is reused as-is.
		ualias := j.GetJoinUsingAlias().GetAliasname()
		if ualias == "" {
			in.synth++
			ualias = fmt.Sprintf("__chub_uj%d", in.synth)
			if j.JoinUsingAlias == nil {
				j.JoinUsingAlias = &pg.Alias{}
			}
			j.JoinUsingAlias.Aliasname = ualias
		}
		join.usingAlias = ualias
		join.mergedCount = len(merged)
		for _, name := range merged {
			lc := findPublic(l.layout, name)
			rc := findPublic(r.layout, name)
			if lc == nil || rc == nil {
				in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: USING column absent from a join side", ErrLayoutUnfreezable)}
				return nil
			}
			using[name] = true
			col := outCol{name: name, src: ualias,
				refs: []colRef{{item: join, ord: len(out.cols), qual: ualias, name: name}}}
			in.mergeLeafProof(j.GetJointype(), lc, rc, &col)
			if in.err != nil {
				return nil
			}
			out.cols = append(out.cols, col)
		}
	}
	appendSide := func(layout *itemLayout) {
		for _, c := range layout.cols {
			if c.witness {
				out.cols = append(out.cols, c)
				continue
			}
			if using[c.name] {
				continue
			}
			out.cols = append(out.cols, c)
		}
	}
	appendSide(l.layout)
	appendSide(r.layout)
	out.opaque = l.layout.opaque || r.layout.opaque
	return out
}

// mergeLeafProof applies PostgreSQL's buildMergedJoinVar outcome for one
// merged USING column: the merged output IS a leaf Var verbatim only when
// that Var needs no coercion — INNER prefers left then right, LEFT keeps
// left, RIGHT keeps right, FULL keeps none. "No coercion" follows
// select_common_type plus select_common_typmod: the shared typmod survives
// only when both inputs already have the common type and equal typmods.
// Absent evidence (no metadata capability, untyped column) records the
// merge undecided — a later sort-key proof must fail with
// ErrTypeResolutionUnavailable rather than guess.
func (in *injector) mergeLeafProof(jt pg.JoinType, lc, rc *outCol, col *outCol) {
	col.deps = sortSourceRefs(unionSourceRefs(lc.deps, rc.deps))
	col.depsComplete = lc.depsComplete && rc.depsComplete
	if lc.typ.OID == 0 || rc.typ.OID == 0 {
		col.mergeUndecided = true
		col.candidates = mergeCandidates(jt, lc, rc)
		col.fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
		return
	}
	common := lc.typ.OID
	if common != rc.typ.OID {
		mr, ok := in.res.(ColumnMetadataResolver)
		if !ok {
			col.mergeUndecided = true
			col.candidates = mergeCandidates(jt, lc, rc)
			col.fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
			return
		}
		co, err := mr.CommonType(lc.typ.OID, rc.typ.OID)
		if err != nil {
			in.err = fmt.Errorf("resolve common type of %d/%d: %w",
				lc.typ.OID, rc.typ.OID, err)
			return
		}
		if co == 0 {
			in.err = fmt.Errorf("common type of %d/%d: provider returned no verdict: %w",
				lc.typ.OID, rc.typ.OID, ErrTypeResolutionUnavailable)
			return
		}
		common = co
	}
	commonTypmod := int32(-1)
	if lc.typ.OID == common && rc.typ.OID == common && lc.typ.Typmod == rc.typ.Typmod {
		commonTypmod = lc.typ.Typmod
	}
	col.typ = ColumnType{OID: common, Typmod: commonTypmod}
	plainL := lc.typ.OID == common && lc.typ.Typmod == commonTypmod
	plainR := rc.typ.OID == common && rc.typ.Typmod == commonTypmod
	var keep *outCol
	switch jt {
	case pg.JoinType_JOIN_INNER:
		if plainL {
			keep = lc
		} else if plainR {
			keep = rc
		}
	case pg.JoinType_JOIN_LEFT:
		if plainL {
			keep = lc
		}
	case pg.JoinType_JOIN_RIGHT:
		if plainR {
			keep = rc
		}
	}
	if keep != nil {
		col.refs = append(col.refs, keep.refs...)
		col.relOID = keep.relOID
		col.attNum = keep.attNum
		col.fdOrigin = keep.fdOrigin
	} else {
		col.fdOrigin = FDOrigin{Kind: FDOriginNoColumnOrigin}
	}
}

func mergeCandidates(jt pg.JoinType, lc, rc *outCol) []colRef {
	switch jt {
	case pg.JoinType_JOIN_LEFT:
		return append([]colRef(nil), lc.refs...)
	case pg.JoinType_JOIN_RIGHT:
		return append([]colRef(nil), rc.refs...)
	case pg.JoinType_JOIN_INNER:
		out := append([]colRef(nil), lc.refs...)
		return append(out, rc.refs...)
	}
	return nil
}

// findPublic returns the public column of a layout by output name.
func findPublic(l *itemLayout, name string) *outCol {
	for i := range l.cols {
		if !l.cols[i].witness && l.cols[i].name == name {
			return &l.cols[i]
		}
	}
	return nil
}

// layoutWithAlias clones a layout stamping the referencing alias as each
// public column's source qualifier — under an alias the inner qualifiers
// (leaf aliases, internal USING names) are unreachable, so every public
// column must route through the alias. Witness cols keep their recorded
// src (the attested RTE alias inside the source's own scope).
func layoutWithAlias(l *itemLayout, alias string) *itemLayout {
	if l == nil {
		return &itemLayout{opaque: true}
	}
	out := &itemLayout{opaque: l.opaque, cols: cloneCols(l.cols)}
	for i := range out.cols {
		if !out.cols[i].witness && alias != "" {
			out.cols[i].src = alias
		}
	}
	return out
}

func cloneCols(cols []outCol) []outCol {
	out := make([]outCol, len(cols))
	for i, c := range cols {
		c.refs = append([]colRef(nil), c.refs...)
		c.candidates = append([]colRef(nil), c.candidates...)
		c.deps = append([]SourceRef(nil), c.deps...)
		c.coveredSources = append([]SourceOccurrenceID(nil), c.coveredSources...)
		out[i] = c
	}
	return out
}

// valuesLayout computes a `(VALUES ...)` derived table's columns: the row
// arity comes from the first row; names are the alias column list or PG's
// columnN defaults. Each output position's dependencies are the union of
// that position's expression across all rows — a LATERAL column reference
// or a correlated SubLink therefore reaches the real terminal source
// instead of the derived occurrence's own slot.
func (in *injector) valuesLayout(sel *pg.SelectStmt, alias *pg.Alias, dr *depResolver) *itemLayout {
	rows := sel.GetValuesLists()
	if len(rows) == 0 {
		return &itemLayout{opaque: true}
	}
	arity := len(rows[0].GetList().GetItems())
	names := make([]string, arity)
	for i := range names {
		names[i] = fmt.Sprintf("column%d", i+1)
	}
	for i, c := range alias.GetColnames() {
		if i >= arity {
			break
		}
		if s := c.GetString_(); s != nil {
			names[i] = s.GetSval()
		}
	}
	out := &itemLayout{}
	for pos := range names {
		c := outCol{name: names[pos]}
		var deps []SourceRef
		complete := true
		for _, row := range rows {
			items := row.GetList().GetItems()
			if pos >= len(items) {
				// Ragged VALUES lists are a parse-time error upstream; keep
				// the record unresolved rather than guess.
				complete = false
				break
			}
			sub, ok := dr.exprDeps(items[pos])
			deps = unionSourceRefs(deps, sub)
			complete = complete && ok
			if in.err != nil {
				return out
			}
		}
		c.deps = sortSourceRefs(deps)
		c.depsComplete = complete
		if complete {
			c.fdOrigin = FDOrigin{Kind: FDOriginNoColumnOrigin}
		} else {
			c.fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
		}
		out.cols = append(out.cols, c)
	}
	return out
}

// materializeDeep resolves entity leaves inside an item tree (join legs).
func (in *injector) materializeDeep(it *fromItemRef) {
	if it == nil {
		return
	}
	in.materialize(it)
	for _, ch := range it.children {
		in.materializeDeep(ch)
	}
}

// ---------- freezing ----------

// freezeTargets expands `*`/`x.*` against original public columns and rejects
// whole-row composite consumption of witness-bearing items.
func (in *injector) freezeTargets(sel *pg.SelectStmt, items []*fromItemRef) {
	byAlias := map[string]*fromItemRef{}
	for _, it := range items {
		for _, leaf := range flattenLeaves(it) {
			if leaf.alias != "" {
				byAlias[leaf.alias] = leaf
			}
		}
	}
	var frozen []*pg.Node
	for _, t := range sel.GetTargetList() {
		rt := t.GetResTarget()
		cr := rt.GetVal().GetColumnRef()
		if rt == nil || cr == nil || !hasStar(cr.GetFields()) {
			if rt != nil {
				if e := in.checkCompositeRef(rt.GetVal(), byAlias); e != nil {
					in.err = e
					return
				}
			}
			frozen = append(frozen, t)
			continue
		}
		switch {
		case len(cr.GetFields()) == 1:
			// Bare `*` — keep it verbatim whenever nothing carries injected
			// columns: PostgreSQL then computes USING/NATURAL merges, join
			// types, and column source metadata itself. Expansion is forced
			// only when a witness-carrying item would leak internal columns.
			needExpand := false
			for _, it := range items {
				if it.layout == nil || it.layout.opaque {
					in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: * over opaque FROM item", ErrLayoutUnfreezable)}
					return
				}
				if hasWitnessCols(it.layout) {
					needExpand = true
				}
			}
			if !needExpand {
				frozen = append(frozen, t)
				continue
			}
			for _, it := range items {
				frozen = append(frozen, in.publicExpansion(it)...)
				if in.err != nil {
					return
				}
			}
		default:
			// `x.*` — keep verbatim when the addressed item exposes only
			// original columns (entities, clean derived tables, CTE names
			// after column-aliasing — PostgreSQL expands those correctly).
			// Expand explicitly only when injected witness cols must be
			// filtered out of the visible layout.
			name := starQualifierName(cr.GetFields())
			if name == "" {
				frozen = append(frozen, t)
				continue
			}
			it := byAlias[name]
			switch {
			case it == nil || it.entity != nil || !hasWitnessCols(it.layout):
				frozen = append(frozen, t)
			default:
				for _, c := range it.layout.cols {
					if !c.witness {
						frozen = append(frozen, targetNode(colRefNode(name, c.name), rt.GetName()))
					}
				}
			}
		}
	}
	sel.TargetList = frozen
	// Every other expression position in the layer gets the same
	// composite-consumption check (quals, predicates, window/sort keys).
	var quals []*pg.Node
	var walkQuals func(n *pg.Node)
	walkQuals = func(n *pg.Node) {
		if n == nil {
			return
		}
		if j := n.GetJoinExpr(); j != nil {
			quals = append(quals, j.GetQuals())
			walkQuals(j.GetLarg())
			walkQuals(j.GetRarg())
		}
	}
	for _, f := range sel.GetFromClause() {
		walkQuals(f)
	}
	quals = append(quals,
		sel.GetWhereClause(), sel.GetHavingClause(),
		sel.GetLimitCount(), sel.GetLimitOffset())
	quals = append(quals, sel.GetSortClause()...)
	quals = append(quals, sel.GetWindowClause()...)
	quals = append(quals, sel.GetDistinctClause()...)
	for _, m := range quals {
		if e := in.checkCompositeRef(m, byAlias); e != nil {
			in.err = e
			return
		}
	}
}

// publicExpansion emits explicit targets for one item's original public cols.
func (in *injector) publicExpansion(it *fromItemRef) []*pg.Node {
	switch {
	case it.entity != nil:
		// Real relation: `"alias".*` expands only user columns — keep it.
		return []*pg.Node{targetNode(colRefNode(it.alias, "*"), "")}
	case len(it.children) > 0:
		// Join: expand the merged output — qualified refs via each column's
		// source alias; USING-merged cols unqualified (unique in the output).
		in.materializeDeep(it)
		if in.err != nil {
			return nil
		}
		if it.layout.opaque {
			in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: * over opaque join", ErrLayoutUnfreezable)}
			return nil
		}
		var out []*pg.Node
		for _, c := range it.layout.cols {
			if c.witness {
				continue
			}
			if c.src != "" {
				out = append(out, targetNode(colRefNode(c.src, c.name), ""))
			} else {
				out = append(out, targetNode(colRefNode(c.name), ""))
			}
		}
		return out
	case it.layout.opaque:
		in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: * over opaque FROM item", ErrLayoutUnfreezable)}
		return nil
	default:
		var out []*pg.Node
		for _, c := range it.layout.cols {
			if !c.witness {
				out = append(out, targetNode(colRefNode(it.alias, c.name), ""))
			}
		}
		return out
	}
}
