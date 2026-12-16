package pgsql

import (
	"fmt"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type scopeEntry struct {
	item *fromItemRef
	ords []int
}

type fromScope struct {
	byQual map[string]*scopeEntry
	items  []*fromItemRef
	// parent is the scope of the immediately enclosing query level —
	// correlated references resolve innermost-first then walk outward;
	// nil at the outermost analyzed level.
	parent *fromScope
}

func partsKey(parts ...string) string {
	return strings.Join(parts, "\x00")
}

func buildScope(items []*fromItemRef) *fromScope {
	sc := &fromScope{byQual: map[string]*scopeEntry{}, items: items}
	var walk func(it *fromItemRef)
	walk = func(it *fromItemRef) {
		if it == nil {
			return
		}
		for _, ch := range it.children {
			walk(ch)
		}
		if len(it.children) > 0 {
			if it.usingAlias != "" {
				e := &scopeEntry{item: it, ords: make([]int, it.mergedCount)}
				for i := range e.ords {
					e.ords[i] = i
				}
				sc.byQual[partsKey(it.usingAlias)] = e
			}
			return
		}
		e := &scopeEntry{item: it}
		if it.alias != "" {
			sc.byQual[partsKey(it.alias)] = e
		}
		if it.entity != nil && it.entity.Schema != "" &&
			it.node.GetRangeVar().GetAlias() == nil {
			sc.byQual[partsKey(it.entity.Schema, it.entity.Name)] = e
		}
	}
	for _, it := range items {
		walk(it)
	}
	return sc
}

func (e *scopeEntry) lookup(qual, name string) (colRef, bool) {
	var found colRef
	n := 0
	pub := 0
	for i := range e.item.layout.cols {
		c := &e.item.layout.cols[i]
		if c.witness {
			continue
		}
		if (e.ords == nil || ordIn(e.ords, pub)) && c.name == name {
			found = colRef{item: e.item, ord: pub, qual: qual, name: name}
			n++
		}
		pub++
	}
	if n == 1 {
		return found, true
	}
	return colRef{}, false
}

// lookupBare resolves an unqualified column name innermost-first: a name
// that matches anything at the current level never falls through to the
// parent scope, even when ambiguous (PostgreSQL would report that error).
func (s *fromScope) lookupBare(name string) (colRef, bool) {
	for sc := s; sc != nil; sc = sc.parent {
		var found colRef
		n := 0
		for _, it := range sc.items {
			pub := 0
			for i := range it.layout.cols {
				c := &it.layout.cols[i]
				if c.witness {
					continue
				}
				if c.name == name {
					found = colRef{item: it, ord: pub, name: name}
					n++
				}
				pub++
			}
		}
		if n > 0 {
			return found, n == 1
		}
	}
	return colRef{}, false
}

func (s *fromScope) resolveFields(fields []*pg.Node) (colRef, bool) {
	var parts []string
	for _, f := range fields {
		sv := f.GetString_()
		if sv == nil {
			return colRef{}, false
		}
		parts = append(parts, sv.GetSval())
	}
	if len(parts) == 1 {
		return s.lookupBare(parts[0])
	}
	// A qualifier visible at this level owns the lookup — an absent column
	// there is an error upstream, not a reason to escape outward.
	for sc := s; sc != nil; sc = sc.parent {
		if e := sc.byQual[partsKey(parts[:len(parts)-1]...)]; e != nil {
			return e.lookup(strings.Join(parts[:len(parts)-1], "."), parts[len(parts)-1])
		}
	}
	return colRef{}, false
}

func (s *fromScope) allMaterialized() bool {
	for sc := s; sc != nil; sc = sc.parent {
		for _, it := range sc.items {
			if !itemAllMaterialized(it) {
				return false
			}
		}
	}
	return true
}

func itemAllMaterialized(it *fromItemRef) bool {
	if it == nil || it.layout == nil || it.layout.opaque {
		return false
	}
	for _, ch := range it.children {
		if !itemAllMaterialized(ch) {
			return false
		}
	}
	return true
}

func isPGSystemColumn(name string) bool {
	switch strings.ToLower(name) {
	case "ctid", "xmin", "xmax", "cmin", "cmax", "tableoid":
		return true
	default:
		return false
	}
}

func (s *fromScope) isAmbiguousFields(parts []string) bool {
	if len(parts) == 1 {
		for sc := s; sc != nil; sc = sc.parent {
			n := 0
			for _, it := range sc.items {
				for i := range it.layout.cols {
					c := &it.layout.cols[i]
					if c.witness {
						continue
					}
					if c.name == parts[0] {
						n++
					}
				}
			}
			if n > 0 {
				return n > 1
			}
		}
		return false
	}
	for sc := s; sc != nil; sc = sc.parent {
		if e := sc.byQual[partsKey(parts[:len(parts)-1]...)]; e != nil {
			n := 0
			pub := 0
			colName := parts[len(parts)-1]
			for i := range e.item.layout.cols {
				c := &e.item.layout.cols[i]
				if c.witness {
					continue
				}
				if (e.ords == nil || ordIn(e.ords, pub)) && c.name == colName {
					n++
				}
				pub++
			}
			return n > 1
		}
	}
	return false
}

// unknownColumnError rejects an unresolvable ColumnRef as validation_failed
// when every FROM item in the scope chain has a concrete (non-opaque) column
// layout and the referenced column is neither ambiguous nor a PostgreSQL
// system column. When any item is opaque, it returns nil so callers preserve
// ProofUnresolved instead of falsely rejecting valid queries.
func (s *fromScope) unknownColumnError(fields []*pg.Node) error {
	if !s.allMaterialized() {
		return nil
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		sv := f.GetString_()
		if sv == nil {
			return nil
		}
		parts = append(parts, sv.GetSval())
	}
	if len(parts) == 0 {
		return nil
	}
	if isPGSystemColumn(parts[len(parts)-1]) {
		return nil
	}
	if s.isAmbiguousFields(parts) {
		return nil
	}
	return &RejectError{
		Code:    "validation_failed",
		Message: fmt.Sprintf("unknown column %q", strings.Join(parts, ".")),
	}
}

// itemByFields resolves a whole-item reference such as `orders` or
// `app.orders` to its FROM item, as opposed to a public column slot.
func (s *fromScope) itemByFields(fields []*pg.Node) *fromItemRef {
	var parts []string
	for _, f := range fields {
		sv := f.GetString_()
		if sv == nil {
			return nil
		}
		parts = append(parts, sv.GetSval())
	}
	if len(parts) == 0 {
		return nil
	}
	for sc := s; sc != nil; sc = sc.parent {
		if e := sc.byQual[partsKey(parts...)]; e != nil {
			return e.item
		}
	}
	return nil
}

func ordIn(ords []int, ord int) bool {
	for _, o := range ords {
		if o == ord {
			return true
		}
	}
	return false
}

func colAtPublic(it *fromItemRef, ord int) *outCol {
	pub := 0
	for i := range it.layout.cols {
		if it.layout.cols[i].witness {
			continue
		}
		if pub == ord {
			return &it.layout.cols[i]
		}
		pub++
	}
	return nil
}

// publicCols builds the layer's user-visible output columns post-freeze —
// names plus each column's type/attribute evidence and provenance
// references resolved in the ORIGINAL FROM scope (walking its correlated
// parent chain). Names are materialized before expression dependencies run
// so SQL92 output-name binding (ORDER BY inside and outside window
// definitions) can reach every target. The second return maps each target
// node to the public index where its output begins — a retained `x.*`
// covers several columns with one node.
func (in *injector) publicCols(sel *pg.SelectStmt, items []*fromItemRef, dr *depResolver) ([]outCol, []int, error) {
	var out []outCol
	var starts []int
	for _, t := range sel.GetTargetList() {
		rt := t.GetResTarget()
		if rt == nil || rt.GetVal() == nil {
			return nil, nil, fmt.Errorf("res-target missing value")
		}
		starts = append(starts, len(out))
		if cr := rt.GetVal().GetColumnRef(); cr != nil && hasStar(cr.GetFields()) {
			// A retained star target contributes its referenced columns —
			// enumerate them from the item layouts (which already carry
			// per-reference column aliases).
			cols, err := in.starCols(cr.GetFields(), items, dr.sc)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, cols...)
			continue
		}
		oc := outCol{name: rt.GetName()}
		if oc.name == "" {
			oc.name = outputNameOf(rt.GetVal())
		}
		if cr := rt.GetVal().GetColumnRef(); cr != nil {
			if ref, ok := dr.sc.resolveFields(cr.GetFields()); ok {
				if src := colAtPublic(ref.item, ref.ord); src != nil {
					oc.typ = src.typ
					oc.relOID = src.relOID
					oc.attNum = src.attNum
					oc.mergeUndecided = src.mergeUndecided
					oc.refs = append([]colRef(nil), src.refs...)
					oc.candidates = append([]colRef(nil), src.candidates...)
					oc.deps = append([]SourceRef(nil), src.deps...)
					oc.depsComplete = src.depsComplete
					oc.fdOrigin = src.fdOrigin
				}
			} else if it := dr.sc.itemByFields(cr.GetFields()); it != nil {
				deps, complete := in.wholeRowDeps(it)
				oc.deps = deps
				oc.depsComplete = complete
				oc.fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
				if complete && it.entity != nil && it.relOID != 0 {
					src := SourceRef{Occurrence: it.occ, Slot: wholeRowSlot()}
					oc.fdOrigin = FDOrigin{Kind: FDOriginKnownColumn, Source: src,
						RelationOID: it.relOID, AttributeNumber: 0}
				}
			} else {
				if err := dr.sc.unknownColumnError(cr.GetFields()); err != nil {
					in.err = err
					return nil, nil, err
				}
				oc.depsComplete = false
				oc.fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
			}
		} else {
			// Expression deps run in phase two — the resolver must already
			// know every public name for SQL92 output-column binding.
			dr.pubExpr[len(out)] = rt.GetVal()
		}
		out = append(out, oc)
	}
	dr.pub = out
	for i := range dr.pub {
		if _, isExpr := dr.pubExpr[i]; isExpr {
			dr.publicDep(i)
			if in.err != nil {
				return nil, nil, in.err
			}
		}
	}
	return dr.pub, starts, nil
}

// wholeRowDeps returns the terminal dependency for a whole-item reference.
// An entity has a dedicated whole-row slot; a non-entity carrier expands to
// the terminal dependencies of its public columns.
func (in *injector) wholeRowDeps(it *fromItemRef) ([]SourceRef, bool) {
	if it == nil || it.layout == nil || it.layout.opaque {
		return nil, false
	}
	if it.entity != nil {
		return []SourceRef{{Occurrence: it.occ, Slot: wholeRowSlot()}}, true
	}
	var deps []SourceRef
	complete := true
	for i := range it.layout.cols {
		c := &it.layout.cols[i]
		if c.witness {
			continue
		}
		deps = unionSourceRefs(deps, c.deps)
		complete = complete && c.depsComplete
	}
	return sortSourceRefs(deps), complete
}

// depResolver carries one SELECT layer's name-resolution context for
// terminal-source dependency analysis: the FROM scope (whose parent chain
// gives correlated references their innermost-first, outward fallback), the
// visible CTE layouts, this layer's named window definitions, and the
// public output columns used by SQL92 ORDER BY/GROUP BY binding.
type depResolver struct {
	in      *injector
	sc      *fromScope
	layouts map[string]*itemLayout
	windows map[string]*pg.WindowDef
	// pub is the layer's public column list; pubExpr marks which entries
	// still owe expression analysis. done/active memoize publicDep so an
	// output-name reference can reach a not-yet-visited target without
	// recursing forever through mutually referencing windows.
	pub     []outCol
	pubExpr map[int]*pg.Node
	done    map[int]bool
	active  map[int]bool
}

// publicDep returns the terminal dependencies of public column i,
// computing expression columns on demand. A cyclic output-name binding
// degrades to incomplete rather than recursing.
func (d *depResolver) publicDep(i int) ([]SourceRef, bool) {
	if d.done[i] {
		return append([]SourceRef(nil), d.pub[i].deps...), d.pub[i].depsComplete
	}
	root, isExpr := d.pubExpr[i]
	if !isExpr {
		d.done[i] = true
		return append([]SourceRef(nil), d.pub[i].deps...), d.pub[i].depsComplete
	}
	if d.active[i] {
		return nil, false
	}
	d.active[i] = true
	deps, ok := d.exprDeps(root)
	delete(d.active, i)
	d.done[i] = true
	d.pub[i].deps = sortSourceRefs(deps)
	d.pub[i].depsComplete = ok
	if ok {
		d.pub[i].fdOrigin = FDOrigin{Kind: FDOriginNoColumnOrigin}
	} else {
		d.pub[i].fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
	}
	return append([]SourceRef(nil), deps...), ok
}

// publicByName finds the output column a bare SQL92 identifier denotes.
// idx>=0 is a usable binding; ambiguous=true reports a duplicate output
// name the caller must not guess at.
func (d *depResolver) publicByName(name string) (idx int, ambiguous bool) {
	idx = -1
	for i := range d.pub {
		if d.pub[i].name == name {
			if idx >= 0 {
				return -1, true
			}
			idx = i
		}
	}
	return idx, false
}

// windowDeps unions the terminal dependencies every clause of one window
// definition contributes: the inherited base window (refname), partition
// keys, ordering keys, and frame offsets. Window ORDER BY keys are plain
// input expressions — PostgreSQL forces SQL99 semantics there, so they
// never bind output names or ordinals. named=true marks an `OVER w`-style
// inline definition whose name field references a WINDOW-clause member;
// a member's own name field is its declaration, never a reference.
func (d *depResolver) windowDeps(wd *pg.WindowDef, seen map[string]bool, named bool) ([]SourceRef, bool) {
	if wd == nil {
		return nil, true
	}
	var deps []SourceRef
	complete := true
	merge := func(sub []SourceRef, ok bool) {
		deps = unionSourceRefs(deps, sub)
		complete = complete && ok
	}
	refs := []string{wd.GetRefname()}
	if named {
		refs = append(refs, wd.GetName())
	}
	for _, name := range refs {
		if name == "" {
			continue
		}
		base := d.windows[name]
		if base == nil || seen[name] {
			merge(nil, false) // unknown or cyclic window — evidence stays incomplete
			continue
		}
		seen[name] = true
		merge(d.windowDeps(base, seen, false))
		delete(seen, name)
	}
	for _, p := range wd.GetPartitionClause() {
		merge(d.exprDeps(p))
	}
	for _, s := range wd.GetOrderClause() {
		if sb := s.GetSortBy(); sb != nil {
			// SQL99 inside a window: bare names are input columns and
			// integers are constants — no output-name/ordinal binding.
			merge(d.exprDeps(sb.GetNode()))
		}
	}
	merge(d.exprDeps(wd.GetStartOffset()))
	merge(d.exprDeps(wd.GetEndOffset()))
	return sortSourceRefs(deps), complete
}

// sortKeyDeps resolves an ORDER BY key under SQL92 rules: ordinals and bare
// identifiers bind the public output column first; anything else resolves
// as a FROM-scope expression.
func (d *depResolver) sortKeyDeps(n *pg.Node) ([]SourceRef, bool) {
	if v, ok := ordinalConst(n); ok {
		if v >= 1 && v <= int64(len(d.pub)) {
			return d.publicDep(int(v - 1))
		}
		return nil, false
	}
	if cr := n.GetColumnRef(); cr != nil && !hasStar(cr.GetFields()) {
		f := cr.GetFields()
		if len(f) == 1 {
			if s := f[0].GetString_(); s != nil {
				idx, ambiguous := d.publicByName(s.GetSval())
				if ambiguous {
					return nil, false
				}
				if idx >= 0 {
					return d.publicDep(idx)
				}
			}
		}
	}
	return d.exprDeps(n)
}

// groupKeyDeps resolves a GROUP BY key: ordinals bind positions, and bare
// names resolve as input columns BEFORE output names — the reverse of
// ORDER BY's precedence.
func (d *depResolver) groupKeyDeps(n *pg.Node) ([]SourceRef, bool) {
	if v, ok := ordinalConst(n); ok {
		if v >= 1 && v <= int64(len(d.pub)) {
			return d.publicDep(int(v - 1))
		}
		return nil, false
	}
	if cr := n.GetColumnRef(); cr != nil && !hasStar(cr.GetFields()) {
		if _, ok := d.sc.resolveFields(cr.GetFields()); ok {
			return d.exprDeps(n) // input column wins over an output name
		}
		f := cr.GetFields()
		if len(f) == 1 {
			if s := f[0].GetString_(); s != nil {
				idx, ambiguous := d.publicByName(s.GetSval())
				if ambiguous {
					return nil, false
				}
				if idx >= 0 {
					return d.publicDep(idx)
				}
			}
		}
	}
	return d.exprDeps(n)
}

// exprDeps collects every terminal source slot an expression reads.
// ColumnRefs resolve in the correlated scope chain, SubLinks contribute
// their suppressed-layer summary (never a false empty set), and FuncCall
// windows pull in the addressed definition's own clauses.
func (d *depResolver) exprDeps(root *pg.Node) ([]SourceRef, bool) {
	var deps []SourceRef
	complete := true
	merge := func(sub []SourceRef, ok bool) {
		deps = unionSourceRefs(deps, sub)
		complete = complete && ok
	}
	walkTree(msgOf(root), func(_ *walkCtx, m protoreflect.Message) bool {
		if d.in.err != nil {
			return false
		}
		switch v := m.Interface().(type) {
		case *pg.ColumnRef:
			fields := v.GetFields()
			if hasStar(fields) {
				it := d.sc.itemByFields(fields[:len(fields)-1])
				merge(d.in.wholeRowDeps(it))
				return false
			}
			if ref, ok := d.sc.resolveFields(fields); ok {
				if src := colAtPublic(ref.item, ref.ord); src != nil {
					deps = unionSourceRefs(deps, src.deps)
					complete = complete && src.depsComplete
				} else {
					complete = false
				}
			} else if it := d.sc.itemByFields(fields); it != nil {
				merge(d.in.wholeRowDeps(it))
			} else {
				if err := d.sc.unknownColumnError(fields); err != nil {
					d.in.err = err
					return false
				}
				complete = false
			}
			return false
		case *pg.FuncCall:
			// `over` is the FuncCall's window definition — handle it here
			// (named/indirect references included) and descend only into the
			// call's own argument/filter subtrees.
			merge(d.windowDeps(v.GetOver(), map[string]bool{}, true))
			for _, a := range v.GetArgs() {
				merge(d.exprDeps(a))
			}
			for _, a := range v.GetAggOrder() {
				merge(d.exprDeps(a))
			}
			merge(d.exprDeps(v.GetAggFilter()))
			return false
		case *pg.SubLink:
			if te := v.GetTestexpr(); te != nil {
				merge(d.exprDeps(te))
			}
			merge(d.in.subLinkDeps(v, d))
			return false
		}
		return true
	})
	if d.in.err != nil {
		return nil, false
	}
	return sortSourceRefs(deps), complete
}

// subLinkDeps processes the subselect in suppressed mode and returns the
// layer's complete dependency summary. The inner layer inherits the
// enclosing scope as its correlated parent. It runs against the real
// subtree so RangeVar node → RefID mapping stays pointer-local and exact.
func (in *injector) subLinkDeps(sl *pg.SubLink, d *depResolver) ([]SourceRef, bool) {
	if sl == nil || sl.GetSubselect() == nil {
		return nil, true
	}
	sub := sl.GetSubselect().GetSelectStmt()
	if sub == nil {
		return nil, false
	}
	layout, ok := in.subLayouts[sub]
	if !ok {
		rep, got := in.selectStmt(sub, d.layouts, false, d.sc)
		if rep != sub {
			sl.Subselect.Node = &pg.Node_SelectStmt{SelectStmt: rep}
			sub = rep
		}
		layout = got
		if layout != nil {
			in.subLayouts[sub] = layout
		}
	}
	if in.err != nil || layout == nil {
		return nil, false
	}
	return append([]SourceRef(nil), layout.allDeps...), layout.allDepsComplete
}

// fillLayerDeps stores the complete dependency summary for one SELECT
// layer. Public targets plus predicate/sort/group/window/VALUES/join
// expressions are all part of a SubLink summary when this layer is
// referenced from one. Sort keys bind output names like PostgreSQL's
// ORDER BY; GROUP BY keys prefer input columns over output names.
func (in *injector) fillLayerDeps(sel *pg.SelectStmt, dr *depResolver, layout *itemLayout) {
	var deps []SourceRef
	complete := true
	merge := func(sub []SourceRef, ok bool) {
		deps = unionSourceRefs(deps, sub)
		complete = complete && ok
	}
	for i := range dr.pub {
		deps = unionSourceRefs(deps, dr.pub[i].deps)
		complete = complete && dr.pub[i].depsComplete
	}
	merge(dr.exprDeps(sel.GetWhereClause()))
	merge(dr.exprDeps(sel.GetHavingClause()))
	merge(dr.exprDeps(sel.GetLimitOffset()))
	merge(dr.exprDeps(sel.GetLimitCount()))
	for _, n := range sel.GetSortClause() {
		if sb := n.GetSortBy(); sb != nil {
			merge(dr.sortKeyDeps(sb.GetNode()))
		}
	}
	for _, n := range sel.GetDistinctClause() {
		merge(dr.sortKeyDeps(n))
	}
	for _, n := range sel.GetGroupClause() {
		merge(dr.groupKeyDeps(n))
	}
	for _, n := range sel.GetWindowClause() {
		merge(dr.windowDeps(n.GetWindowDef(), map[string]bool{}, false))
	}
	for _, vl := range sel.GetValuesLists() {
		merge(dr.exprDeps(vl))
	}
	var walkFrom func(n *pg.Node)
	walkFrom = func(n *pg.Node) {
		if n == nil {
			return
		}
		if j := n.GetJoinExpr(); j != nil {
			merge(dr.exprDeps(j.GetQuals()))
			walkFrom(j.GetLarg())
			walkFrom(j.GetRarg())
			return
		}
		if rf := n.GetRangeFunction(); rf != nil {
			for _, f := range rf.GetFunctions() {
				for _, arg := range f.GetList().GetItems() {
					merge(dr.exprDeps(arg))
				}
			}
			return
		}
		if rtf := n.GetRangeTableFunc(); rtf != nil {
			merge(dr.exprDeps(rtf.GetRowexpr()))
			merge(dr.exprDeps(rtf.GetDocexpr()))
			for _, ns := range rtf.GetNamespaces() {
				merge(dr.exprDeps(ns))
			}
			for _, c := range rtf.GetColumns() {
				merge(dr.exprDeps(c))
			}
			return
		}
		if ts := n.GetRangeTableSample(); ts != nil {
			for _, a := range ts.GetArgs() {
				merge(dr.exprDeps(a))
			}
			merge(dr.exprDeps(ts.GetRepeatable()))
		}
	}
	for _, n := range sel.GetFromClause() {
		walkFrom(n)
	}
	if in.err != nil {
		return
	}
	layout.allDeps = sortSourceRefs(deps)
	layout.allDepsComplete = complete
}

// windowIndex maps this layer's WINDOW-clause definitions by name —
// the namespace `OVER w` and window inheritance (`refname`) resolve in.
func windowIndex(sel *pg.SelectStmt) map[string]*pg.WindowDef {
	wc := sel.GetWindowClause()
	if len(wc) == 0 {
		return nil
	}
	idx := make(map[string]*pg.WindowDef, len(wc))
	for _, n := range wc {
		if wd := n.GetWindowDef(); wd != nil && wd.GetName() != "" {
			idx[wd.GetName()] = wd
		}
	}
	return idx
}
