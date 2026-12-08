// Package pgsql implements the PostgreSQL governed read-only query front half
// (spec G4/G5/G10 stage: parse → guard → classify → qualify → inject).
package pgsql

import (
	"errors"
	"fmt"

	pg "github.com/pganalyze/pg_query_go/v6"
)

// internalPrefix reserves the namespace for injected/internal identifiers.
// User-visible columns or aliases carrying it are rejected rather than
// colliding with injection bookkeeping.
const internalPrefix = "__chub_"

// ColumnResolver supplies the FROM-position column names of a real relation —
// the layout-freezing metadata. In production the binding gate feeds it from
// the post-touch attribute map; tests provide a stub. Consulted lazily:
// statements whose layout never needs concrete base-table names never call it.
type ColumnResolver interface {
	// Columns returns the column names of schema.name in FROM-position
	// order. schema=="" means the pinned schema (unqualified pre-rewrite).
	// An absent relation must return an error wrapping ErrRelationNotFound;
	// any other error is treated as an internal failure, not a user-facing
	// rejection — its text is never copied into a RejectError message.
	Columns(schema, name string) ([]string, error)
}

type ColumnType struct {
	OID    uint32
	Typmod int32
}

type ColumnMetadata struct {
	Name            string
	Type            ColumnType
	RelationOID     uint32
	AttributeNumber int16
}

type ColumnMetadataResolver interface {
	ColumnMetadata(schema, name string) ([]ColumnMetadata, error)
	CommonType(leftOID, rightOID uint32) (uint32, error)
}

var ErrTypeResolutionUnavailable = errors.New("pgsql: type resolution metadata unavailable")

// ErrRelationNotFound is the sentinel a ColumnResolver wraps when the
// relation is absent — the only resolver outcome mapped to a governed
// rejection (query_object_not_found).
var ErrRelationNotFound = errors.New("relation not found")

// EntityKey identifies the entity a witness column attests — its qualified
// schema.name identity at rewrite time (the binding gate maps it to an OID).
type EntityKey struct {
	Schema string
	Name   string
}

// WitnessRecord maps one top-level-output witness column to the original
// entity occurrences it covers and the current carrier it binds. The executor
// compares each witness FieldDescription.DataTypeOID against every covered
// entity's bound reltype.
type WitnessRecord struct {
	Column            string
	Entity            EntityKey
	Alias             string
	CoveredSources    []SourceOccurrenceID
	CarrierOccurrence SourceOccurrenceID
}

// InjectResult is the rewritten statement plus its injection record.
type InjectResult struct {
	Tree      *pg.ParseResult
	Witnesses []WitnessRecord // top-level witness columns, in output order
	// WitnessPositions are the zero-based output column indexes that carry
	// witnesses — the executor strips them by position, never by name.
	WitnessPositions []int
	Public           []string            // user-visible output column names
	PublicProofs     []PublicColumnProof // PublicProofs[i] describes Public[i]
	SourceCatalog    map[SourceOccurrenceID]SourceOccurrence
}

// InjectWitnesses freezes the visible layout and injects witnesses through
// every SelectStmt layer of an already-qualified parse tree.
func InjectWitnesses(tree *pg.ParseResult, res ColumnResolver) (*InjectResult, error) {
	refs, byNode, err := collectRangeVarRefs(tree)
	if err != nil {
		return nil, err
	}
	return injectWitnesses(tree, res, refs, byNode)
}

func injectWitnesses(tree *pg.ParseResult, res ColumnResolver, refs []RangeVarRef, byNode map[*pg.RangeVar]RefID) (*InjectResult, error) {
	if tree == nil || len(tree.GetStmts()) != 1 {
		return nil, &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v", ErrNotReadOnly)}
	}
	sel := tree.GetStmts()[0].GetStmt().GetSelectStmt()
	if sel == nil {
		return nil, &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v", ErrNotReadOnly)}
	}
	in := &injector{
		res:        res,
		metaCache:  map[*pg.RangeVar]*entityMeta{},
		occByNode:  byNode,
		sources:    map[SourceOccurrenceID]SourceOccurrence{},
		synthID:    -1,
		subLayouts: map[*pg.SelectStmt]*itemLayout{},
	}
	for _, ref := range refs {
		occ := SourceOccurrenceID(ref.RefID)
		kind := SourceEntityRangeVar
		if ref.Kind == RefCTE {
			kind = SourceCTERangeVar
		}
		in.sources[occ] = SourceOccurrence{ID: occ, Kind: kind, RefID: ref.RefID, HasRefID: true}
	}
	rep, layout := in.selectStmt(sel, map[string]*itemLayout{}, true, nil)
	if in.err != nil {
		return nil, in.err
	}
	if rep != sel {
		tree.GetStmts()[0].GetStmt().Node = &pg.Node_SelectStmt{SelectStmt: rep}
	}
	out := &InjectResult{Tree: tree, SourceCatalog: in.sources}
	covered := map[SourceOccurrenceID]bool{}
	for i, c := range layout.cols {
		if c.witness {
			if len(c.coveredSources) == 0 || !c.carrierSet {
				return nil, fmt.Errorf("%w: final witness column %q lacks source identity", ErrEvidenceUnavailable, c.name)
			}
			out.Witnesses = append(out.Witnesses, WitnessRecord{
				Column: c.name, Entity: *c.entity, Alias: c.src,
				CoveredSources:    append([]SourceOccurrenceID(nil), c.coveredSources...),
				CarrierOccurrence: c.carrierOccurrence,
			})
			out.WitnessPositions = append(out.WitnessPositions, i)
			for _, src := range c.coveredSources {
				covered[src] = true
			}
		} else {
			out.Public = append(out.Public, c.name)
			out.PublicProofs = append(out.PublicProofs, PublicColumnProof{
				TransportIndex: i,
				Resolution:     c.proofResolution(),
				Dependencies:   append([]SourceRef(nil), c.deps...),
				FDOrigin:       c.fdOrigin,
			})
		}
	}
	// Coverage: every original entity occurrence must be covered by at least
	// one final witness. A CTE/carrier occurrence alone does not count.
	for _, leaf := range in.leaves {
		if !covered[leaf] {
			return nil, &RejectError{Code: "query_reference_not_witnessable",
				Message: fmt.Sprintf("%v: witness for entity never reaches the output", ErrNotWitnessable)}
		}
	}
	if err := out.validate(in.leaves); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------- layout machinery ----------

// outCol is one column in a FROM item's or SELECT layer's output.
type outCol struct {
	name string
	src  string // qualifier an emitted reference to this column routes through (item alias or join_using_alias); "" = unqualified — never provenance
	// every scope-local spelling the ORIGINAL output item was legally
	// nameable through — provenance for ORDER BY rebinding, never SQL
	refs              []colRef
	typ               ColumnType
	relOID            uint32
	attNum            int16
	mergeUndecided    bool
	candidates        []colRef
	witness           bool
	entity            *EntityKey // set when witness
	deps              []SourceRef
	depsComplete      bool
	fdOrigin          FDOrigin
	coveredSources    []SourceOccurrenceID
	carrierOccurrence SourceOccurrenceID
	carrierSet        bool
}

func (c *outCol) proofResolution() ProofResolution {
	if c == nil || !c.depsComplete || c.fdOrigin.Kind == FDOriginUnresolved {
		return ProofUnresolved
	}
	return ProofComplete
}

type colRef struct {
	item *fromItemRef
	ord  int
	qual string
	name string
}

// itemLayout describes a FROM item's (or SELECT layer's) output columns.
type itemLayout struct {
	cols   []outCol
	opaque bool // column set unknowable — `*` spanning it is unfreezable
	// allDeps is the complete terminal-source summary for this SELECT layer,
	// including WHERE/JOIN/sort expressions — used when a SubLink contributes
	// dependencies without becoming an outer FROM carrier.
	allDeps         []SourceRef
	allDepsComplete bool
}

// fromItemRef is one FROM-clause element plus children for join trees.
type fromItemRef struct {
	layout      *itemLayout
	alias       string
	entity      *EntityKey // non-nil for real relations
	occ         SourceOccurrenceID
	relOID      uint32 // bound relation OID when resolver metadata supplies it
	node        *pg.Node
	children    []*fromItemRef // join leaves
	usingAlias  string
	mergedCount int
}

type entityMeta struct {
	names []string
	metas []ColumnMetadata
}

type injector struct {
	res        ColumnResolver
	metaCache  map[*pg.RangeVar]*entityMeta
	occByNode  map[*pg.RangeVar]RefID
	sources    map[SourceOccurrenceID]SourceOccurrence
	synthID    SourceOccurrenceID
	subLayouts map[*pg.SelectStmt]*itemLayout
	wSeq       int
	synth      int
	err        error
	// leaves registers every original entity RangeVar occurrence that must be
	// covered by a final witness position.
	leaves []SourceOccurrenceID
}

func (in *injector) syntheticOccurrence(kind SourceOccurrenceKind) SourceOccurrenceID {
	id := in.synthID
	in.synthID--
	in.sources[id] = SourceOccurrence{ID: id, Kind: kind}
	return id
}

func (in *injector) occurrenceForNode(n *pg.Node) (SourceOccurrenceID, bool) {
	rv := n.GetRangeVar()
	if rv == nil {
		return 0, false
	}
	id, ok := in.occByNode[rv]
	return SourceOccurrenceID(id), ok
}

// witnessName mints a fresh internal column name outside the avoid set —
// real relations can legitimately carry __chub_-named columns, so emission
// must never collide with names already visible in the layer.
func (in *injector) witnessName(avoid map[string]bool) string {
	for {
		in.wSeq++
		name := fmt.Sprintf("__chub_w%d", in.wSeq)
		if !avoid[name] {
			avoid[name] = true
			return name
		}
	}
}

func resolverErr(kind string, rv *pg.RangeVar, err error) error {
	if errors.Is(err, ErrRelationNotFound) {
		return &RejectError{Code: "query_object_not_found",
			Message: fmt.Sprintf("relation %s.%s not found", rv.GetSchemaname(), rv.GetRelname())}
	}
	return fmt.Errorf("resolve %s for %s.%s: %w",
		kind, rv.GetSchemaname(), rv.GetRelname(), err)
}

// entityMetaFor resolves (cached) column names plus — when the resolver
// implements ColumnMetadataResolver — aligned structured metadata.
// Claimed metadata disagreeing with Columns or carrying zero identity is
// an internal resolver defect, not a query outcome.
func (in *injector) entityMetaFor(rv *pg.RangeVar) (*entityMeta, error) {
	if rv == nil {
		return nil, &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: entity without relation node", ErrLayoutUnfreezable)}
	}
	if m, ok := in.metaCache[rv]; ok {
		return m, nil
	}
	if in.res == nil {
		return nil, &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: column metadata unavailable", ErrLayoutUnfreezable)}
	}
	names, err := in.res.Columns(rv.GetSchemaname(), rv.GetRelname())
	if err != nil {
		return nil, resolverErr("columns", rv, err)
	}
	m := &entityMeta{names: names}
	if mr, ok := in.res.(ColumnMetadataResolver); ok {
		metas, err := mr.ColumnMetadata(rv.GetSchemaname(), rv.GetRelname())
		if err != nil {
			return nil, resolverErr("column metadata", rv, err)
		}
		if len(metas) != len(names) {
			return nil, fmt.Errorf("column metadata for %s.%s: %d entries for %d columns: %w",
				rv.GetSchemaname(), rv.GetRelname(), len(metas), len(names), ErrTypeResolutionUnavailable)
		}
		for i, md := range metas {
			if md.Name != names[i] {
				return nil, fmt.Errorf("column metadata for %s.%s: position %d is %q, Columns says %q: %w",
					rv.GetSchemaname(), rv.GetRelname(), i, md.Name, names[i], ErrTypeResolutionUnavailable)
			}
			if md.Type.OID == 0 || md.RelationOID == 0 || md.AttributeNumber <= 0 {
				return nil, fmt.Errorf("column metadata for %s.%s.%s: incomplete identity: %w",
					rv.GetSchemaname(), rv.GetRelname(), md.Name, ErrTypeResolutionUnavailable)
			}
		}
		m.metas = metas
	}
	in.metaCache[rv] = m
	return m, nil
}

// materialize fills an entity item's layout from the resolver on demand,
// attaching whatever catalog evidence the resolver supplied.
func (in *injector) materialize(it *fromItemRef) {
	if in.err != nil || it == nil || it.entity == nil || !it.layout.opaque {
		return
	}
	m, err := in.entityMetaFor(it.node.GetRangeVar())
	if err != nil {
		in.err = err
		return
	}
	it.layout.cols = nil
	for i, n := range m.names {
		srcRef := SourceRef{Occurrence: it.occ, Slot: columnSlot(i)}
		c := outCol{name: n, src: it.alias,
			deps:         []SourceRef{srcRef},
			depsComplete: true,
			fdOrigin:     FDOrigin{Kind: FDOriginUnresolved},
		}
		if m.metas != nil {
			c.typ = m.metas[i].Type
			c.relOID = m.metas[i].RelationOID
			c.attNum = m.metas[i].AttributeNumber
			c.fdOrigin = FDOrigin{
				Kind:            FDOriginKnownColumn,
				Source:          srcRef,
				RelationOID:     m.metas[i].RelationOID,
				AttributeNumber: m.metas[i].AttributeNumber,
			}
			if i == 0 {
				it.relOID = m.metas[i].RelationOID
			}
		}
		it.layout.cols = append(it.layout.cols, c)
	}
	it.layout.opaque = false
}

func stampRefs(l *itemLayout, it *fromItemRef) {
	if l == nil {
		return
	}
	ord := 0
	for i := range l.cols {
		c := &l.cols[i]
		if c.witness {
			continue
		}
		c.refs = []colRef{{item: it, ord: ord, qual: it.alias, name: c.name}}
		c.mergeUndecided = false
		c.candidates = nil
		ord++
	}
}

// ---------- layer processing ----------

// selectStmt injects one SELECT layer, returning the (possibly replaced —
// DISTINCT wraps Q in D) layer node and its output layout. cteLayouts maps
// visible CTE names to their already-processed layouts.
//
// emit=false suppresses ALL witness work (used for SubLink bodies — a
// subquery inside an expression can never propagate a witness outward, so
// nothing is appended; freezing still runs so `*`/`x.*` there expand to the
// original public columns only).
//
// outerScope is the column scope of the immediately enclosing query level —
// the correlated-reference fallback for names the layer's own FROM items
// cannot resolve. nil marks the outermost analyzed level.
func (in *injector) selectStmt(sel *pg.SelectStmt, cteLayouts map[string]*itemLayout, emit bool, outerScope *fromScope) (*pg.SelectStmt, *itemLayout) {
	if in.err != nil || sel == nil {
		return sel, nil
	}
	in.checkInternalNames(sel)
	if in.err != nil {
		return sel, nil
	}

	// CTE bodies first — same per-position visibility as the collector.
	bodyLayouts := in.cteLayoutsFor(sel, cteLayouts, emit, outerScope)
	if in.err != nil {
		return sel, nil
	}

	// Set-operation node: process leaves through the full layer path, then
	// verify every leaf attests the same entity sequence — a merged witness
	// column must denote one entity, never two.
	if sel.GetOp() != pg.SetOperation_SETOP_NONE {
		return sel, in.setOpLayer(sel, bodyLayouts, emit, outerScope)
	}

	var items []*fromItemRef
	for _, n := range sel.GetFromClause() {
		// items collected so far are the LATERAL-visible preceding items.
		items = append(items, in.fromItem(n, bodyLayouts, emit, items, outerScope))
	}
	if in.err != nil {
		return sel, nil
	}
	sc := buildScope(items)
	sc.parent = outerScope
	in.freezeTargets(sel, items)
	if in.err != nil {
		return sel, nil
	}
	dr := &depResolver{
		in: in, sc: sc, layouts: bodyLayouts, windows: windowIndex(sel),
		pubExpr: map[int]*pg.Node{}, done: map[int]bool{}, active: map[int]bool{},
	}
	pubCols, pubStarts, err := in.publicCols(sel, items, dr)
	if err != nil {
		in.err = err
		return sel, nil
	}
	var publics []string
	for _, c := range pubCols {
		publics = append(publics, c.name)
	}
	in.checkOrdinals(sel, len(publics))
	if in.err != nil {
		return sel, nil
	}

	if !emit {
		// A suppressed subtree (inside a SubLink) can never carry a witness
		// outward — an entity leaf here would execute unproven. The
		// collector already rejects these; keep the injector fail-closed
		// for direct InjectWitnesses callers too.
		for _, it := range items {
			for _, leaf := range flattenLeaves(it) {
				if leaf.entity != nil {
					in.err = &RejectError{Code: "query_reference_not_witnessable",
						Message: fmt.Sprintf("%v: entity inside suppressed subquery", ErrNotWitnessable)}
					return sel, nil
				}
			}
		}
	}
	aggregate := isAggregateLayer(sel)
	var emitted []outCol
	if emit {
		// Names already taken in this layer's output space — publics plus
		// every column any leaf item exposes (real tables may carry
		// __chub_-prefixed user columns).
		taken := map[string]bool{}
		for _, p := range publics {
			taken[p] = true
		}
		for _, it := range items {
			for _, leaf := range flattenLeaves(it) {
				for _, c := range leaf.layout.cols {
					taken[c.name] = true
				}
			}
		}
		for _, it := range items {
			in.emitItemWitnesses(sel, it, aggregate, taken, &emitted)
		}
	}
	if in.err != nil {
		return sel, nil
	}
	// Subqueries inside expression positions are processed with witnesses
	// suppressed — their rows never propagate a witness outward; freezing
	// there keeps `*`/`x.*` honest against injected inner columns. They see
	// this layer's column scope for correlated references.
	in.processSublinks(sel, bodyLayouts, sc)
	if in.err != nil {
		return sel, nil
	}

	layout := &itemLayout{}
	layout.cols = append(cloneCols(pubCols), emitted...)
	in.fillLayerDeps(sel, dr, layout)
	if in.err != nil {
		return sel, nil
	}

	if isPlainDistinct(sel) {
		d, dLayout := in.wrapDistinct(sel, pubCols, pubStarts, emitted, sc)
		if dLayout != nil {
			dLayout.allDeps = append([]SourceRef(nil), layout.allDeps...)
			dLayout.allDepsComplete = layout.allDepsComplete
		}
		return d, dLayout
	}
	return sel, layout
}

// cteLayoutsFor processes one layer's WITH clause and returns the visible
// CTE map: inherited names copied first, local definitions shadowing them.
// A body runs as an ordinary layer whose outer scope is the OWNING query's
// enclosing scope — it may correlate to grandparent-or-higher levels but
// can never see the owning level's own FROM items, which PostgreSQL does
// not expose to a CTE definition.
func (in *injector) cteLayoutsFor(sel *pg.SelectStmt, inherited map[string]*itemLayout, emit bool, outerScope *fromScope) map[string]*itemLayout {
	bodyLayouts := map[string]*itemLayout{}
	for k, v := range inherited {
		bodyLayouts[k] = v
	}
	if wc := sel.GetWithClause(); wc != nil {
		// Recursive WITH: every sibling name is visible inside every body —
		// register opaque placeholders first (entities are impossible inside
		// recursive bodies; `*` over a placeholder rejects unfreezable).
		if wc.GetRecursive() {
			for _, n := range wc.GetCtes() {
				if c := n.GetCommonTableExpr(); c != nil {
					bodyLayouts[c.GetCtename()] = &itemLayout{opaque: true}
				}
			}
		}
		for _, n := range wc.GetCtes() {
			cte := n.GetCommonTableExpr()
			if cte == nil {
				continue
			}
			var body *itemLayout
			if node := cte.GetCtequery(); node != nil {
				if sub := node.GetSelectStmt(); sub != nil {
					var rep *pg.SelectStmt
					rep, body = in.selectStmt(sub, bodyLayouts, emit, outerScope)
					if rep != sub {
						node.Node = &pg.Node_SelectStmt{SelectStmt: rep}
					}
				}
			}
			if in.err != nil {
				return nil
			}
			if body == nil {
				body = &itemLayout{opaque: true}
			}
			// WITH c(x, y) renames the body's public output positionally.
			if cn := cte.GetAliascolnames(); len(cn) > 0 {
				body = cloneLayoutRenamed(body, cn)
			}
			bodyLayouts[cte.GetCtename()] = body
		}
	}
	return bodyLayouts
}

// setOpLayer injects into UNION/INTERSECT/EXCEPT leaves and merges their
// layouts. Leaves can only reference CTEs/derived sources (the guard rejected
// direct entity refs); leaves may themselves propagate inner witnesses — the
// merge is valid only when every leaf attests the SAME entity per position.
func (in *injector) setOpLayer(sel *pg.SelectStmt, cteLayouts map[string]*itemLayout, emit bool, outerScope *fromScope) *itemLayout {
	lrep, l := in.selectStmt(sel.GetLarg(), cteLayouts, emit, outerScope)
	if lrep != sel.GetLarg() {
		sel.Larg = lrep
	}
	rrep, r := in.selectStmt(sel.GetRarg(), cteLayouts, emit, outerScope)
	if rrep != sel.GetRarg() {
		sel.Rarg = rrep
	}
	if in.err != nil {
		return nil
	}
	if l == nil || r == nil {
		in.err = &RejectError{Code: "query_not_allowed", Message: fmt.Sprintf("%v: set-operation leaf has no layout", ErrLayoutUnfreezable)}
		return nil
	}
	lw, rw := witnessCols(l), witnessCols(r)
	if len(lw) != len(rw) {
		in.err = &RejectError{Code: "query_reference_not_witnessable",
			Message: fmt.Sprintf("%v: set-operation branches differ in attested sources", ErrNotWitnessable)}
		return nil
	}
	for i := range lw {
		if *lw[i].entity != *rw[i].entity {
			in.err = &RejectError{Code: "query_reference_not_witnessable",
				Message: fmt.Sprintf("%v: set-operation merges different attested sources", ErrNotWitnessable)}
			return nil
		}
	}
	if in.err != nil {
		return nil
	}
	setOpCarrier := in.syntheticOccurrence(SourceGeneratedCarrier)
	out := &itemLayout{opaque: l.opaque, cols: cloneCols(l.cols)}
	rp := publicColsOf(r)
	pub := 0
	wit := 0
	for i := range out.cols {
		if out.cols[i].witness {
			if wit < len(rw) {
				out.cols[i].coveredSources = sortSourceIDs(unionSourceOccurrences(out.cols[i].coveredSources, rw[wit].coveredSources))
				out.cols[i].carrierOccurrence = setOpCarrier
				out.cols[i].carrierSet = true
			}
			wit++
			continue
		}
		out.cols[i].refs = nil
		out.cols[i].mergeUndecided = false
		out.cols[i].candidates = nil
		out.cols[i].relOID = 0
		out.cols[i].attNum = 0
		if pub < len(rp) {
			out.cols[i].deps = sortSourceRefs(unionSourceRefs(out.cols[i].deps, rp[pub].deps))
			out.cols[i].depsComplete = out.cols[i].depsComplete && rp[pub].depsComplete
			if out.cols[i].depsComplete {
				out.cols[i].fdOrigin = FDOrigin{Kind: FDOriginNoColumnOrigin}
			} else {
				out.cols[i].fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
			}
		} else {
			out.cols[i].depsComplete = false
			out.cols[i].fdOrigin = FDOrigin{Kind: FDOriginUnresolved}
		}
		lt := out.cols[i].typ
		out.cols[i].typ = ColumnType{}
		if pub < len(rp) && lt.OID != 0 && rp[pub].typ.OID != 0 {
			rt := rp[pub].typ
			common := lt.OID
			if lt.OID != rt.OID {
				if mr, ok := in.res.(ColumnMetadataResolver); ok {
					co, err := mr.CommonType(lt.OID, rt.OID)
					if err != nil {
						in.err = fmt.Errorf("resolve set-op common type of %d/%d: %w", lt.OID, rt.OID, err)
						return nil
					}
					if co == 0 {
						in.err = fmt.Errorf("set-op common type of %d/%d: provider returned no verdict: %w", lt.OID, rt.OID, ErrTypeResolutionUnavailable)
						return nil
					}
					common = co
				} else {
					common = 0
				}
			}
			if common != 0 {
				tm := int32(-1)
				if lt.OID == common && rt.OID == common && lt.Typmod == rt.Typmod {
					tm = lt.Typmod
				}
				out.cols[i].typ = ColumnType{OID: common, Typmod: tm}
			}
		}
		pub++
	}
	out.allDeps = sortSourceRefs(unionSourceRefs(l.allDeps, r.allDeps))
	out.allDepsComplete = l.allDepsComplete && r.allDepsComplete
	return out
}

func publicColsOf(l *itemLayout) []*outCol {
	var out []*outCol
	for i := range l.cols {
		if !l.cols[i].witness {
			out = append(out, &l.cols[i])
		}
	}
	return out
}

func witnessCols(l *itemLayout) []*outCol {
	var out []*outCol
	for i := range l.cols {
		if l.cols[i].witness {
			out = append(out, &l.cols[i])
		}
	}
	return out
}

// ---------- FROM items ----------
