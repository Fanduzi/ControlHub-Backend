package pgsql

import (
	"fmt"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// starCols enumerates the public columns a retained `*`/`x.*` target
// expands to — item layouts carry per-reference aliases and provenance,
// so the list matches what PostgreSQL will emit. Retained stars are only
// kept over witness-free items, so no internal names can appear here.
func (in *injector) starCols(fields []*pg.Node, items []*fromItemRef, sc *fromScope) ([]outCol, error) {
	publics := func(l *itemLayout) ([]outCol, error) {
		if l == nil || l.opaque {
			return nil, fmt.Errorf("%v: cannot enumerate star columns of opaque item", ErrLayoutUnfreezable)
		}
		var cols []outCol
		for _, c := range l.cols {
			if !c.witness {
				cols = append(cols, c)
			}
		}
		return cloneCols(cols), nil
	}
	if len(fields) == 1 {
		var out []outCol
		for _, it := range items {
			cols, err := publics(it.layout)
			if err != nil {
				return nil, err
			}
			out = append(out, cols...)
		}
		return out, nil
	}
	var q []string
	for _, f := range fields[:len(fields)-1] {
		if s := f.GetString_(); s == nil {
			return nil, fmt.Errorf("%v: unsupported star qualifier", ErrLayoutUnfreezable)
		} else {
			q = append(q, s.GetSval())
		}
	}
	var e *scopeEntry
	for s := sc; s != nil; s = s.parent {
		if e = s.byQual[partsKey(q...)]; e != nil {
			break
		}
	}
	if e == nil {
		return nil, fmt.Errorf("%v: star qualifier %q resolves to no FROM item", ErrLayoutUnfreezable, strings.Join(q, "."))
	}
	cols, err := publics(e.item.layout)
	if err != nil {
		return nil, err
	}
	if e.ords == nil {
		return cols, nil
	}
	var out []outCol
	for i, c := range cols {
		if ordIn(e.ords, i) {
			out = append(out, c)
		}
	}
	return out, nil
}

// outputNameOf derives a target's public name the way PostgreSQL's
// FigureColname does for the node kinds this workbench can emit or receive —
// a wrong name here would rename a user-visible column after Q+D wrapping.
func outputNameOf(v *pg.Node) string {
	switch n := v.GetNode().(type) {
	case *pg.Node_ColumnRef:
		f := n.ColumnRef.GetFields()
		if len(f) > 0 {
			if s := f[len(f)-1].GetString_(); s != nil {
				return s.GetSval()
			}
		}
	case *pg.Node_FuncCall:
		if name := funcName(n.FuncCall); name != "" {
			return name
		}
	case *pg.Node_TypeCast:
		// `expr::type` keeps the argument's name when it is a column
		// reference (SELECT id::text → column "id"); otherwise the output
		// takes the target type's final name segment.
		if cr := n.TypeCast.GetArg().GetColumnRef(); cr != nil {
			f := cr.GetFields()
			if len(f) > 0 {
				if s := f[len(f)-1].GetString_(); s != nil {
					return s.GetSval()
				}
			}
		}
		if tn := n.TypeCast.GetTypeName(); tn != nil && len(tn.GetNames()) > 0 {
			if s := tn.GetNames()[len(tn.GetNames())-1].GetString_(); s != nil {
				return strings.ToLower(s.GetSval())
			}
		}
	case *pg.Node_CaseExpr:
		return "case"
	case *pg.Node_CoalesceExpr:
		return "coalesce"
	case *pg.Node_MinMaxExpr:
		if n.MinMaxExpr.GetOp() == pg.MinMaxOp_IS_GREATEST {
			return "greatest"
		}
		return "least"
	case *pg.Node_SubLink:
		if n.SubLink.GetSubLinkType() == pg.SubLinkType_EXISTS_SUBLINK {
			return "exists"
		}
	case *pg.Node_XmlExpr:
		return "xml"
	}
	return "?column?"
}

// checkCompositeRef rejects whole-row references to witness-bearing items —
// `d` alone or `d.*`-as-composite of an injected derived/CTE cannot attest
// which public columns were visible.
func (in *injector) checkCompositeRef(n *pg.Node, byAlias map[string]*fromItemRef) error {
	var err error
	walkTree(msgOf(n), func(ctx *walkCtx, m protoreflect.Message) bool {
		if err != nil {
			return false
		}
		cr, ok := m.Interface().(*pg.ColumnRef)
		if !ok {
			return true
		}
		f := cr.GetFields()
		var name string
		if len(f) == 1 {
			if s := f[0].GetString_(); s != nil {
				name = s.GetSval()
			}
		} else if hasStar(f) {
			// nested x.* inside an expression (ROW(x.*), (x).*) — composite
			// expansion of a witnessed source can't be safely stripped
			name = starQualifierName(f)
		}
		if name != "" {
			if it, hit := byAlias[name]; hit && it.entity == nil && hasWitnessCols(it.layout) {
				err = &RejectError{Code: "query_reference_not_witnessable",
					Message: fmt.Sprintf("%v: whole-row composite of witnessed source", ErrNotWitnessable)}
				return false
			}
		}
		return true
	})
	return err
}

// checkOrdinals rejects GROUP/ORDER ordinals outside the original public
// column count — otherwise an originally-invalid ordinal would silently bind
// an appended witness column.
func (in *injector) checkOrdinals(sel *pg.SelectStmt, publicCount int) {
	check := func(n *pg.Node) bool {
		v, ok := ordinalConst(n)
		return !ok || v <= int64(publicCount)
	}
	for _, g := range sel.GetGroupClause() {
		if !check(g) {
			in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: GROUP BY ordinal out of range", ErrLayoutUnfreezable)}
			return
		}
	}
	for _, s := range sel.GetSortClause() {
		if sb := s.GetSortBy(); sb != nil && !check(sb.GetNode()) {
			in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: ORDER BY ordinal out of range", ErrLayoutUnfreezable)}
			return
		}
	}
}

// ---------- witness emission ----------

// emitItemWitnesses appends this layer's witness targets for one top-level
// FROM item: a fresh witness per entity LEAF plus propagation of every
// witness leaf items already carry (per the receiving layer's shape).
func (in *injector) emitItemWitnesses(sel *pg.SelectStmt, it *fromItemRef, aggregate bool, taken map[string]bool, emitted *[]outCol) {
	for _, leaf := range flattenLeaves(it) {
		if in.err != nil {
			return
		}
		if leaf.entity != nil {
			name := in.witnessName(taken)
			sel.TargetList = append(sel.GetTargetList(),
				targetNode(in.newWitnessExpr(leaf.alias, aggregate), name))
			*emitted = append(*emitted, outCol{name: name, witness: true, entity: leaf.entity, src: leaf.alias,
				coveredSources:    []SourceOccurrenceID{leaf.occ},
				carrierOccurrence: leaf.occ, carrierSet: true})
			continue
		}
		for _, c := range leaf.layout.cols {
			if !c.witness {
				continue
			}
			name := in.witnessName(taken)
			sel.TargetList = append(sel.GetTargetList(),
				targetNode(in.propagateExpr(leaf.alias, c.name, aggregate), name))
			*emitted = append(*emitted, outCol{name: name, witness: true, entity: c.entity, src: leaf.alias,
				coveredSources:    append([]SourceOccurrenceID(nil), c.coveredSources...),
				carrierOccurrence: leaf.occ, carrierSet: true})
		}
	}
}

// flattenLeaves yields the leaf items of a FROM item (joins recurse).
func flattenLeaves(it *fromItemRef) []*fromItemRef {
	if it == nil {
		return nil
	}
	if len(it.children) == 0 {
		return []*fromItemRef{it}
	}
	var out []*fromItemRef
	for _, ch := range it.children {
		out = append(out, flattenLeaves(ch)...)
	}
	return out
}

// newWitnessExpr builds the layer-shape-appropriate witness expression.
func (in *injector) newWitnessExpr(alias string, aggregate bool) *pg.Node {
	rowRef := colRefNode(alias, "*")
	if !aggregate {
		return &pg.Node{Node: &pg.Node_CaseExpr{CaseExpr: &pg.CaseExpr{
			Args: []*pg.Node{{Node: &pg.Node_CaseWhen{CaseWhen: &pg.CaseWhen{
				Expr:   boolConst(false),
				Result: rowRef,
			}}}},
		}}}
	}
	return filterAggSubscript(rowRef)
}

func (in *injector) propagateExpr(alias, col string, aggregate bool) *pg.Node {
	ref := colRefNode(alias, col)
	if !aggregate {
		return ref
	}
	return filterAggSubscript(ref)
}

// filterAggSubscript wraps an expression as
// (pg_catalog.array_agg(<expr>) FILTER (WHERE FALSE))[1] — always NULL, typed
// as the wrapped expression's element type (the bound reltype).
func filterAggSubscript(inner *pg.Node) *pg.Node {
	agg := &pg.Node{Node: &pg.Node_FuncCall{FuncCall: &pg.FuncCall{
		Funcname:  []*pg.Node{strNode("pg_catalog"), strNode("array_agg")},
		Args:      []*pg.Node{inner},
		AggFilter: boolConst(false),
	}}}
	return &pg.Node{Node: &pg.Node_AIndirection{AIndirection: &pg.A_Indirection{
		Arg: agg,
		Indirection: []*pg.Node{{Node: &pg.Node_AIndices{AIndices: &pg.A_Indices{
			Uidx: intConst32(1),
		}}}},
	}}}
}

// cloneLayoutRenamed returns a copy of l with the first len(colnames) public
// columns renamed positionally (WITH c(a,b) semantics: a shorter list renames
// a prefix, trailing names survive).
func cloneLayoutRenamed(l *itemLayout, colnames []*pg.Node) *itemLayout {
	out := &itemLayout{opaque: l.opaque, cols: cloneCols(l.cols)}
	pub := 0
	for i := range out.cols {
		if out.cols[i].witness {
			continue
		}
		if pub < len(colnames) {
			out.cols[i].name = colnames[pub].GetString_().GetSval()
		}
		pub++
	}
	return out
}

// processSublinks rewrites subquery expressions hanging off this layer
// (predicates, target expressions, join quals, sort/window keys, VALUES
// rows). Their bodies are processed with witnesses suppressed — a sublink
// can never carry a witness outward, but `*` inside it must still be frozen
// so injected inner columns never leak into its row width.
func (in *injector) processSublinks(sel *pg.SelectStmt, layouts map[string]*itemLayout, outer *fromScope) {
	var exprs []*pg.Node
	collect := func(n *pg.Node) {
		if n != nil {
			exprs = append(exprs, n)
		}
	}
	for _, t := range sel.GetTargetList() {
		collect(t.GetResTarget().GetVal())
	}
	collect(sel.GetWhereClause())
	collect(sel.GetHavingClause())
	collect(sel.GetLimitOffset())
	collect(sel.GetLimitCount())
	for _, s := range sel.GetSortClause() {
		collect(s.GetSortBy().GetNode())
	}
	for _, d := range sel.GetDistinctClause() {
		collect(d)
	}
	for _, w := range sel.GetWindowClause() {
		wd := w.GetWindowDef()
		for _, p := range wd.GetPartitionClause() {
			collect(p)
		}
		for _, g := range wd.GetOrderClause() {
			collect(g.GetSortBy().GetNode())
		}
		collect(wd.GetStartOffset())
		collect(wd.GetEndOffset())
	}
	for _, vl := range sel.GetValuesLists() {
		for _, e := range vl.GetList().GetItems() {
			collect(e)
		}
	}
	var walkFrom func(n *pg.Node)
	walkFrom = func(n *pg.Node) {
		if n == nil {
			return
		}
		if j := n.GetJoinExpr(); j != nil {
			collect(j.GetQuals())
			walkFrom(j.GetLarg())
			walkFrom(j.GetRarg())
			return
		}
		if rf := n.GetRangeFunction(); rf != nil {
			for _, f := range rf.GetFunctions() {
				for _, arg := range f.GetList().GetItems() {
					collect(arg)
				}
			}
		}
	}
	for _, f := range sel.GetFromClause() {
		walkFrom(f)
	}
	for _, e := range exprs {
		in.sublinksIn(e, layouts, outer)
		if in.err != nil {
			return
		}
	}
}

// sublinksIn finds every SubLink below an expression root and processes its
// subselect with witness emission suppressed. The inner layer inherits the
// enclosing scope as its correlated parent.
func (in *injector) sublinksIn(root *pg.Node, layouts map[string]*itemLayout, outer *fromScope) {
	walkTree(msgOf(root), func(_ *walkCtx, m protoreflect.Message) bool {
		if in.err != nil {
			return false
		}
		n, ok := m.Interface().(*pg.Node)
		if !ok {
			return true
		}
		sl := n.GetSubLink()
		if sl == nil {
			return true
		}
		// testexpr can itself contain sublinks (e.g. `(sub) IN (sub)`).
		if te := sl.GetTestexpr(); te != nil {
			in.sublinksIn(te, layouts, outer)
		}
		if sub := sl.GetSubselect().GetSelectStmt(); sub != nil {
			if _, done := in.subLayouts[sub]; !done {
				rep, layout := in.selectStmt(sub, layouts, false, outer)
				if rep != sub {
					sl.Subselect.Node = &pg.Node_SelectStmt{SelectStmt: rep}
					sub = rep
				}
				if layout != nil {
					in.subLayouts[sub] = layout
				}
			}
		}
		return false // nested sublinks are reached by the recursive calls
	})
}

// ---------- DISTINCT → Q + D ----------

// wrapDistinct turns a plain-DISTINCT layer (already frozen + injected per
// its own shape) into the independent dedup layer D. D wraps Q in a derived
// table with a positional internal column list, groups ONLY by the original
// user columns (never global aggregation → empty input yields zero rows),
// carries witnesses via the aggregate template, restores original public
// names (duplicates included), and receives ORDER BY/LIMIT/OFFSET once.
func (in *injector) wrapDistinct(q *pg.SelectStmt, pubCols []outCol, pubStarts []int, emitted []outCol, sc *fromScope) (*pg.SelectStmt, *itemLayout) {
	sortKeys := q.GetSortClause()
	limitCount, limitOffset := q.GetLimitCount(), q.GetLimitOffset()
	limitOption := q.GetLimitOption()

	publics := make([]string, 0, len(pubCols))
	for _, c := range pubCols {
		publics = append(publics, c.name)
	}

	// Original public target expressions — for rebinding non-positional
	// ORDER BY keys. Witness targets always sit at the tail, so the matchable
	// prefix is exactly the non-witness slice (a retained `x.*` node simply
	// never proto-equals an ORDER key). ColumnRef keys bind through the
	// ORIGINAL FROM scope's reference identities, expression keys against
	// these target exprs.
	targets := q.GetTargetList()
	var targetExprs []*pg.Node
	var exprPublicIdx []int
	for i, t := range targets[:len(targets)-len(emitted)] {
		targetExprs = append(targetExprs, t.GetResTarget().GetVal())
		exprPublicIdx = append(exprPublicIdx, pubStarts[i])
	}

	q.DistinctClause = nil
	q.SortClause = nil
	q.LimitCount = nil
	q.LimitOffset = nil
	q.LimitOption = 0 // UNDEFINED — the flag moves to D with the values

	colNames := make([]*pg.Node, 0, len(publics)+len(emitted))
	userAlias := make([]string, 0, len(publics))
	for i := range publics {
		userAlias = append(userAlias, fmt.Sprintf("__chub_u%d", i+1))
		colNames = append(colNames, strNode(userAlias[i]))
	}
	for _, w := range emitted {
		colNames = append(colNames, strNode(w.name))
	}

	// Q is a fresh node — the caller substitutes D for q in its parent edge.
	d := &pg.SelectStmt{
		Op: pg.SetOperation_SETOP_NONE, // proto3 zero is UNDEFINED, not NONE
		FromClause: []*pg.Node{{Node: &pg.Node_RangeSubselect{RangeSubselect: &pg.RangeSubselect{
			Subquery: &pg.Node{Node: &pg.Node_SelectStmt{SelectStmt: q}},
			Alias:    &pg.Alias{Aliasname: "__chub_q", Colnames: colNames},
		}}}},
		LimitCount:  limitCount,
		LimitOffset: limitOffset,
		LimitOption: limitOption, // LIMIT/FETCH/WITH-TIES flag rides with it
	}
	var newEmitted []outCol
	for i, name := range publics {
		d.TargetList = append(d.TargetList, targetNode(colRefNode("__chub_q", userAlias[i]), name))
		d.GroupClause = append(d.GroupClause, colRefNode("__chub_q", userAlias[i]))
	}
	taken := map[string]bool{}
	for _, p := range publics {
		taken[p] = true
	}
	dCarrier := in.syntheticOccurrence(SourceGeneratedCarrier)
	for _, w := range emitted {
		fresh := in.witnessName(taken)
		d.TargetList = append(d.TargetList, targetNode(
			filterAggSubscript(colRefNode("__chub_q", w.name)), fresh))
		newEmitted = append(newEmitted, outCol{name: fresh, witness: true, entity: w.entity, src: "__chub_q",
			coveredSources:    append([]SourceOccurrenceID(nil), w.coveredSources...),
			carrierOccurrence: dCarrier, carrierSet: true})
	}
	for _, sk := range sortKeys {
		if sb := sk.GetSortBy(); sb != nil {
			key := sb.GetNode()
			idx, missing := rebindSortKey(key, pubCols, targetExprs, exprPublicIdx, sc)
			if idx >= 0 {
				sb.Node = intConst(int64(idx + 1))
			} else if missing {
				in.err = fmt.Errorf("%w: DISTINCT ORDER BY key requires USING merge-source proof", ErrTypeResolutionUnavailable)
				return nil, nil
			} else if containsQualifiedRef(key) {
				// An unrebound key that still names an inner alias (o.id)
				// would parse against D but fail at name resolution — D's
				// FROM holds only __chub_q. Reject rather than emit
				// unrunnable SQL.
				in.err = &RejectError{Code: "query_not_allowed",
					Message: fmt.Sprintf("%v: DISTINCT ORDER BY key not resolvable in dedup layer", ErrLayoutUnfreezable)}
				return nil, nil
			}
		}
		d.SortClause = append(d.SortClause, sk)
	}
	out := &itemLayout{cols: cloneCols(pubCols)}
	out.cols = append(out.cols, newEmitted...)
	return d, out
}

func hasRef(refs []colRef, ref colRef) bool {
	for _, r := range refs {
		if r.item == ref.item && r.ord == ref.ord {
			return true
		}
	}
	return false
}

func appendRefs(dst []colRef, src []colRef) []colRef {
	for _, r := range src {
		if !hasRef(dst, r) {
			dst = append(dst, r)
		}
	}
	return dst
}

func refSetsShare(a, b []colRef) bool {
	for _, r := range a {
		if hasRef(b, r) {
			return true
		}
	}
	return false
}

func refSetEqual(a, b []colRef) bool {
	if len(a) != len(b) {
		return false
	}
	for _, r := range a {
		if !hasRef(b, r) {
			return false
		}
	}
	return true
}

func possibleLeafsOf(r colRef) (leafs []colRef, open bool) {
	if r.item == nil {
		return nil, false
	}
	if len(r.item.children) == 0 {
		return []colRef{r}, false
	}
	c := colAtPublic(r.item, r.ord)
	if c == nil {
		return nil, false
	}
	return possibleLeafs(c, r.item, r.ord)
}

func possibleLeafs(c *outCol, join *fromItemRef, ord int) (leafs []colRef, open bool) {
	src := c.refs
	if c.mergeUndecided {
		src = c.candidates
		open = true
	}
	for _, r := range src {
		if join != nil && r.item == join && r.ord == ord {
			if !c.mergeUndecided && len(src) == 1 {
				return []colRef{r}, false
			}
			continue
		}
		sub, o := possibleLeafsOf(r)
		leafs = appendRefs(leafs, sub)
		open = open || o
	}
	return leafs, open
}

func colLeafs(c *outCol) (leafs []colRef, open bool) {
	if c.mergeUndecided {
		var out []colRef
		for _, cand := range c.candidates {
			sub, _ := possibleLeafsOf(cand)
			out = appendRefs(out, sub)
		}
		return out, true
	}
	var out []colRef
	open = false
	for _, r := range c.refs {
		sub, o := possibleLeafsOf(r)
		out = appendRefs(out, sub)
		open = open || o
	}
	return out, open
}

func matchPublicRef(publics []outCol, ref colRef) (int, bool) {
	for i := range publics {
		if hasRef(publics[i].refs, ref) {
			return i, false
		}
	}
	keyLeafs, keyOpen := possibleLeafsOf(ref)
	for i := range publics {
		colLeafs, colOpen := colLeafs(&publics[i])
		if !refSetsShare(keyLeafs, colLeafs) {
			continue
		}
		if keyOpen || colOpen {
			return -1, true
		}
		return i, false
	}
	return -1, false
}

func samePublicOutputs(publics []outCol, match []int, exprAt map[int]*pg.Node) (equal, missing bool) {
	f0, open0 := colLeafs(&publics[match[0]])
	e0 := exprAt[match[0]]
	for _, m := range match[1:] {
		fm, openM := colLeafs(&publics[m])
		if !open0 && !openM && len(f0) > 0 && refSetEqual(f0, fm) {
			continue
		}
		if e0 != nil && exprAt[m] != nil && protoEqualIgnoringLocations(e0, exprAt[m]) {
			continue
		}
		if open0 || openM {
			return false, true
		}
		return false, false
	}
	return true, false
}

// rebindSortKey maps an original ORDER BY key to the 0-based user-column
// index it denotes. A bare identifier binds output names first (SQL92 —
// output columns shadow same-named inputs); qualified keys resolve in the
// ORIGINAL FROM scope and match publics by surviving-Var identity, so leaf
// qualifiers, bare merged names, and join_using_alias spellings all bind
// when they denote the same Var. The second return flags the missing-
// evidence case: only an unproven USING merge could make the key denote
// an output.
func rebindSortKey(key *pg.Node, publics []outCol, exprs []*pg.Node, exprPublicIdx []int, sc *fromScope) (int, bool) {
	if n, ok := ordinalConst(key); ok {
		if n >= 1 && n <= int64(len(publics)) {
			return int(n - 1), false
		}
		return -1, false
	}
	exprAt := map[int]*pg.Node{}
	for i, e := range exprs {
		if cr := e.GetColumnRef(); cr != nil && hasStar(cr.GetFields()) {
			continue
		}
		exprAt[exprPublicIdx[i]] = e
	}
	if cr := key.GetColumnRef(); cr != nil && !hasStar(cr.GetFields()) {
		f := cr.GetFields()
		if len(f) == 1 {
			if s := f[0].GetString_(); s != nil {
				var match []int
				for i := range publics {
					if publics[i].name == s.GetSval() {
						match = append(match, i)
					}
				}
				switch {
				case len(match) == 1:
					return match[0], false
				case len(match) > 1:
					eq, miss := samePublicOutputs(publics, match, exprAt)
					if eq {
						return match[0], false
					}
					return -1, miss
				}
			}
		}
		if ref, ok := sc.resolveFields(f); ok {
			if idx, missing := matchPublicRef(publics, ref); idx >= 0 || missing {
				return idx, missing
			}
		}
	}
	for i, e := range exprs {
		if protoEqualIgnoringLocations(key, e) {
			return exprPublicIdx[i], false
		}
	}
	return -1, false
}

// ---------- classification helpers ----------

// isPlainDistinct reports `SELECT DISTINCT` (empty placeholder nodes) vs
// DISTINCT ON (real expression nodes) or no distinctness.
func isPlainDistinct(sel *pg.SelectStmt) bool {
	dc := sel.GetDistinctClause()
	if len(dc) == 0 {
		return false
	}
	for _, n := range dc {
		if n.GetNode() != nil {
			return false
		}
	}
	return true
}

// isAggregateLayer picks the witness template: GROUP BY / GROUPING SETS /
// HAVING / aggregate calls make the layer aggregate; window-only stays
// ordinary (an aggregate witness there would force single-row grouping).
func isAggregateLayer(sel *pg.SelectStmt) bool {
	if len(sel.GetGroupClause()) > 0 || sel.GetHavingClause() != nil {
		return true
	}
	// Aggregates anywhere at THIS level collapse the layer's rows — not just
	// the target list: ORDER BY and named-window definitions evaluate at the
	// same scope. SubLink bodies carry their own scope and never count;
	// FuncCall.over is a window function, not a plain aggregate.
	var roots []*pg.Node
	roots = append(roots, sel.GetTargetList()...)
	roots = append(roots, sel.GetSortClause()...)
	roots = append(roots, sel.GetWindowClause()...)
	roots = append(roots, sel.GetDistinctClause()...)
	for _, t := range roots {
		found := false
		walkTree(msgOf(t), func(ctx *walkCtx, m protoreflect.Message) bool {
			if found {
				return false
			}
			// A SubLink's subquery has its own aggregation scope — aggregates
			// inside it never make THIS layer an aggregate layer.
			if _, isSub := m.Interface().(*pg.SubLink); isSub {
				return false
			}
			if fc, ok := m.Interface().(*pg.FuncCall); ok {
				if fc.GetOver() == nil && isAggregateFunc(fc) {
					found = true
					return false
				}
				// fc.over != nil → window function; keep descending — an
				// aggregate inside window args still groups this layer.
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

// isAggregateFunc recognizes aggregate calls in parse trees — either by
// aggregate-only structure (FILTER/WITHIN GROUP/DISTINCT/star) or by builtin
// name on the unqualified final segment.
func isAggregateFunc(fc *pg.FuncCall) bool {
	if fc.GetAggFilter() != nil || len(fc.GetAggOrder()) > 0 || fc.GetAggStar() || fc.GetAggDistinct() || fc.GetAggWithinGroup() {
		return true
	}
	_, ok := builtinAggregates[funcName(fc)]
	return ok
}

var builtinAggregates = map[string]struct{}{
	"count": {}, "sum": {}, "avg": {}, "min": {}, "max": {},
	"array_agg": {}, "string_agg": {}, "json_agg": {}, "jsonb_agg": {},
	"json_object_agg": {}, "jsonb_object_agg": {},
	"bit_and": {}, "bit_or": {}, "bit_xor": {}, "bool_and": {}, "bool_or": {},
	"every": {}, "variance": {}, "var_samp": {}, "var_pop": {},
	"stddev": {}, "stddev_samp": {}, "stddev_pop": {},
	"corr": {}, "covar_pop": {}, "covar_samp": {},
	"regr_avgx": {}, "regr_avgy": {}, "regr_count": {}, "regr_intercept": {},
	"regr_r2": {}, "regr_slope": {}, "regr_sxx": {}, "regr_sxy": {}, "regr_syy": {},
	"percentile_cont": {}, "percentile_disc": {}, "mode": {},
	"grouping": {}, "xmlagg": {},
}
