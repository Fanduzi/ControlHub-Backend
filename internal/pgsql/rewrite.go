// Package pgsql implements the PostgreSQL governed read-only query front half
// (spec G4/G5/G10 stage: parse → guard → classify → qualify → inject).
package pgsql

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/proto"
)

// RewriteResult is the full pipeline output.
type RewriteResult struct {
	SQL              string              // executable transport SQL (deparsed)
	Witnesses        []WitnessRecord     // top-level witness columns to verify + strip
	WitnessPositions []int               // final transport indexes carrying witnesses
	Public           []string            // user-visible output column names
	PublicProofs     []PublicColumnProof // PublicProofs[i] describes Public[i]
	SourceCatalog    map[SourceOccurrenceID]SourceOccurrence
	Refs             []RangeVarRef // original entity + CTE references for the binding gate
	Qualified        string        // canonical schema-qualified text (pre-injection)
}

// Rewrite runs guard → canonical qualification → witness injection → deparse.
// resolve supplies relation column metadata for layout freezing; pass nil for
// statements that provably need none (a nil resolver still rejects freezes
// that need names, loudly).
func Rewrite(statement, pinnedSchema string, res ColumnResolver) (*RewriteResult, error) {
	r, _, err := rewrite(statement, pinnedSchema, res, nil)
	return r, err
}

func RewritePaginated(statement, pinnedSchema string, res ColumnResolver, opts PageOptions) (*RewriteResult, PageWindow, error) {
	return rewrite(statement, pinnedSchema, res, &opts)
}

// RewriteFromGuardPaginated reuses a GuardPG result produced for exactly the
// same statement. It is the thin cross-package seam the future T7 executor
// uses after its binding gate has inspected the original RefID set; callers
// cannot pair a GuardResult with different text or a mutated tree.
func RewriteFromGuardPaginated(statement, pinnedSchema string, gr *GuardResult, res ColumnResolver, opts PageOptions) (*RewriteResult, PageWindow, error) {
	return rewriteFromGuard(statement, pinnedSchema, gr, res, &opts)
}

func rewrite(statement, pinnedSchema string, res ColumnResolver, opts *PageOptions) (*RewriteResult, PageWindow, error) {
	gr, err := GuardPG(statement)
	if err != nil {
		return nil, PageWindow{}, err
	}
	return rewriteFromGuard(statement, pinnedSchema, gr, res, opts)
}

func rewriteFromGuard(statement, pinnedSchema string, gr *GuardResult, res ColumnResolver, opts *PageOptions) (*RewriteResult, PageWindow, error) {
	if err := validateGuardResult(statement, gr); err != nil {
		return nil, PageWindow{}, err
	}
	activeRes, recorder, hasMetaRes := wrapResolverForRecording(res)
	cacheKey := rewritePlanKey{
		statement:    statement,
		pinnedSchema: pinnedSchema,
		hasMetaRes:   hasMetaRes,
	}
	if opts != nil {
		cacheKey.hasOpts = true
		cacheKey.page = opts.Page
		cacheKey.pageSize = opts.PageSize
		cacheKey.maxRows = opts.MaxRows
	}
	if cachedRes, cachedWin, ok := defaultRewriteCache.get(cacheKey, res); ok {
		return cachedRes, cachedWin, nil
	}

	// The statement's ParamRef number set is pipeline invariant: every stage
	// below must preserve it exactly — duplicated reference nodes are legal,
	// an appeared or vanished number never is.
	params := paramRefNumbers(gr.Tree)
	qualified, err := QualifyEntities(statement, pinnedSchema, gr.Refs)
	if err != nil {
		return nil, PageWindow{}, err
	}
	// Qualify entity RangeVars in-place on a private clone of the validated AST
	// instead of incurring a redundant pgquery.Parse(qualified) WASM call; the
	// deparsed transport SQL is still verified via pgquery.Parse(deparsed) below.
	reTree := proto.Clone(gr.Tree).(*pg.ParseResult)
	if err := qualifyASTInPlace(reTree, gr.Refs, pinnedSchema); err != nil {
		return nil, PageWindow{}, err
	}
	if err := requireSameParamSet(params, reTree); err != nil {
		return nil, PageWindow{}, err
	}
	byNode, err := mapCanonicalRefs(gr.Refs, reTree, pinnedSchema)
	if err != nil {
		return nil, PageWindow{}, err
	}
	var win PageWindow
	if opts != nil {
		win, err = PaginatePG(reTree, *opts)
		if err != nil {
			return nil, PageWindow{}, err
		}
	}
	inj, err := injectWitnesses(reTree, activeRes, gr.Refs, byNode)
	if err != nil {
		return nil, PageWindow{}, err
	}
	if err := requireSameParamSet(params, inj.Tree); err != nil {
		return nil, PageWindow{}, err
	}
	deparsed, err := deparseTree(inj.Tree)
	if err != nil {
		return nil, PageWindow{}, &RejectError{Code: "query_not_allowed", Message: "pgsql: injected rewrite failed to deparse"}
	}
	// The transport text is generated SQL — verify it reparses before it can
	// reach a connection, so a deparse defect fails closed here, not on the
	// server. The round-trip tree is discarded; positions/records come from
	// the injected AST.
	verify, err := pgquery.Parse(deparsed)
	if err != nil || len(verify.GetStmts()) != 1 {
		return nil, PageWindow{}, &RejectError{Code: "query_not_allowed", Message: "pgsql: injected rewrite failed to reparse"}
	}
	if err := requireSameParamSet(params, verify); err != nil {
		return nil, PageWindow{}, err
	}
	out := &RewriteResult{
		SQL:              deparsed,
		Witnesses:        inj.Witnesses,
		WitnessPositions: inj.WitnessPositions,
		Public:           inj.Public,
		PublicProofs:     inj.PublicProofs,
		SourceCatalog:    inj.SourceCatalog,
		Refs:             gr.Refs,
		Qualified:        qualified,
	}
	defaultRewriteCache.put(cacheKey, recorder.snap, out, win)
	return out, win, nil
}

// qualifyASTInPlace sets RangeVar.Schemaname = pinnedSchema on every RefEntity
// node in the cloned AST, matching by RefPath so CTEs and already-qualified
// references stay untouched.
func qualifyASTInPlace(tree *pg.ParseResult, original []RangeVarRef, pinnedSchema string) error {
	collected, byNode, err := collectRangeVarRefs(tree)
	if err != nil {
		return err
	}
	if len(collected) != len(original) {
		return fmt.Errorf("%w: cloned AST has %d RangeVars for %d original refs", ErrEvidenceUnavailable, len(collected), len(original))
	}
	origByPath := make(map[string]RangeVarRef, len(original))
	for _, o := range original {
		origByPath[refPathKey(o.Path)] = o
	}
	for node, id := range byNode {
		orig, ok := origByPath[refPathKey(collected[id].Path)]
		if !ok {
			return fmt.Errorf("%w: cloned RangeVar %d missing original structural path", ErrEvidenceUnavailable, id)
		}
		if orig.Kind == RefEntity {
			node.Schemaname = pinnedSchema
		}
	}
	return nil
}

// validateGuardResult rejects a GuardResult that was not produced by GuardPG
// for this exact statement/tree pair, or whose exported fields were changed.
func validateGuardResult(statement string, gr *GuardResult) error {
	if gr == nil || gr.statement == "" || gr.statement != statement {
		return fmt.Errorf("%w: statement and GuardResult come from different analyses", ErrEvidenceUnavailable)
	}
	fp, err := guardFingerprint(gr.statement, gr.Tree)
	if err != nil {
		return err
	}
	if !bytes.Equal(fp[:], gr.fingerprint[:]) {
		return fmt.Errorf("%w: GuardResult tree does not match its analysis", ErrEvidenceUnavailable)
	}
	if len(gr.Tree.GetStmts()) != 1 || gr.Stmt == nil || gr.Tree.GetStmts()[0].GetStmt().GetSelectStmt() != gr.Stmt {
		return fmt.Errorf("%w: GuardResult statement pointer is inconsistent", ErrEvidenceUnavailable)
	}
	actual, _, err := collectRangeVarRefs(gr.Tree)
	if err != nil {
		return err
	}
	if !rangeVarRefsEqual(actual, gr.Refs) {
		return fmt.Errorf("%w: GuardResult refs do not match its original tree", ErrEvidenceUnavailable)
	}
	return nil
}

func rangeVarRefsEqual(a, b []RangeVarRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].RefID != b[i].RefID || a[i].Kind != b[i].Kind || a[i].Name != b[i].Name ||
			a[i].Schema != b[i].Schema || a[i].Catalog != b[i].Catalog || a[i].Alias != b[i].Alias ||
			a[i].Loc != b[i].Loc || a[i].Witnessable != b[i].Witnessable || !refPathEqual(a[i].Path, b[i].Path) {
			return false
		}
	}
	return true
}

func refPathEqual(a, b RefPath) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// mapCanonicalRefs aligns the original refs to RangeVar nodes in the
// canonical reparsed tree by RefPath only. RefEntity → pinned-schema
// RefQualified is the sole permitted shape change; collection order is
// never consulted — originals are indexed by their structural path.
func mapCanonicalRefs(original []RangeVarRef, tree *pg.ParseResult, pinnedSchema string) (map[*pg.RangeVar]RefID, error) {
	canonical, byCanonicalNode, err := collectRangeVarRefs(tree)
	if err != nil {
		return nil, err
	}
	if len(canonical) != len(original) {
		return nil, fmt.Errorf("%w: canonical rewrite has %d RangeVars for %d original refs", ErrEvidenceUnavailable, len(canonical), len(original))
	}
	origByPath := make(map[string]RangeVarRef, len(original))
	for _, o := range original {
		key := refPathKey(o.Path)
		if _, dup := origByPath[key]; dup {
			return nil, fmt.Errorf("%w: original ref set has a duplicate structural path", ErrEvidenceUnavailable)
		}
		origByPath[key] = o
	}
	out := make(map[*pg.RangeVar]RefID, len(original))
	used := make(map[RefID]bool, len(original))
	for node, canonicalID := range byCanonicalNode {
		idx := int(canonicalID)
		if idx < 0 || idx >= len(canonical) {
			return nil, fmt.Errorf("%w: canonical RangeVar id %d outside collected ref set", ErrEvidenceUnavailable, canonicalID)
		}
		canon := canonical[idx]
		orig, ok := origByPath[refPathKey(canon.Path)]
		if !ok {
			return nil, fmt.Errorf("%w: canonical RangeVar %d has no matching original structural path", ErrEvidenceUnavailable, canon.RefID)
		}
		if !canonicalRefShapeMatches(orig, canon, pinnedSchema) {
			return nil, fmt.Errorf("%w: RangeVar %d changed shape during qualification", ErrEvidenceUnavailable, orig.RefID)
		}
		if used[orig.RefID] {
			return nil, fmt.Errorf("%w: canonical refs collapse onto original %d", ErrEvidenceUnavailable, orig.RefID)
		}
		used[orig.RefID] = true
		out[node] = orig.RefID
	}
	if len(out) != len(original) {
		return nil, fmt.Errorf("%w: canonical RangeVar mapping is incomplete", ErrEvidenceUnavailable)
	}
	return out, nil
}

// refPathKey encodes a structural path for map lookup. Frames carry only
// fixed-width ASCII fields and indexes, so NUL separators cannot collide.
func refPathKey(p RefPath) string {
	var b strings.Builder
	for _, f := range p {
		b.WriteString(f.parent)
		b.WriteByte(0)
		b.WriteString(f.field)
		b.WriteByte(0)
		b.WriteString(strconv.Itoa(f.index))
		b.WriteByte(0)
		b.WriteString(f.child)
		b.WriteByte(0)
	}
	return b.String()
}

func canonicalRefShapeMatches(orig, canon RangeVarRef, pinnedSchema string) bool {
	if orig.Name != canon.Name || orig.Alias != canon.Alias || orig.Witnessable != canon.Witnessable {
		return false
	}
	switch orig.Kind {
	case RefEntity:
		return orig.Schema == "" && orig.Catalog == "" &&
			canon.Kind == RefQualified && canon.Schema == pinnedSchema && canon.Catalog == ""
	case RefQualified:
		return canon.Kind == RefQualified && orig.Schema == canon.Schema && orig.Catalog == canon.Catalog
	case RefCTE:
		return canon.Kind == RefCTE && canon.Schema == "" && canon.Catalog == ""
	default:
		return false
	}
}

// deparseTree deparses a (possibly injected) parse tree to SQL text.
func deparseTree(tree *pg.ParseResult) (string, error) {
	if err := ensureWazeroInitialized(); err != nil {
		return "", err
	}
	return pgquery.Deparse(tree)
}
