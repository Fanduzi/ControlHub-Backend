package service

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/pgsql"
)

// stageAttributes reads the locked attribute map for every touch-confirmed
// relation OID — addressing by OID, never re-picking an object by name.
func (g *pgBindingGate) stageAttributes() error {
	oids := make([]uint32, 0, len(g.byOID))
	for oid := range g.byOID {
		oids = append(oids, oid)
	}
	sort.Slice(oids, func(i, j int) bool { return oids[i] < oids[j] })
	for _, oid := range oids {
		cols, err := g.attributes(oid)
		if err != nil {
			return err
		}
		g.byOID[oid].columns = cols
	}
	for _, ref := range g.refs {
		ref.Columns = g.byOID[ref.Identity.RelationOID].columns
	}
	return nil
}

func (g *pgBindingGate) attributes(oid uint32) ([]pgsql.ColumnMetadata, error) {
	rows, err := g.query(
		`SELECT a.attnum, a.attname, a.atttypid::pg_catalog.oid, a.atttypmod
		   FROM pg_catalog.pg_attribute a
		  WHERE a.attrelid = $1
		    AND a.attnum > 0
		    AND NOT a.attisdropped
		  ORDER BY a.attnum`, oid)
	if err != nil {
		return nil, err
	}
	var cols []pgsql.ColumnMetadata
	for rows.Next() {
		var (
			name   string
			typoid uint32
			typmod int32
			attnum int16
		)
		if err := rows.Scan(&attnum, &name, &typoid, &typmod); err != nil {
			rows.Close()
			return nil, g.fail(err)
		}
		cols = append(cols, pgsql.ColumnMetadata{
			Name:            name,
			Type:            pgsql.ColumnType{OID: typoid, Typmod: typmod},
			RelationOID:     oid,
			AttributeNumber: attnum,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, g.fail(err)
	}
	rows.Close()
	return cols, nil
}

// stageViewDeps expands every bound view/materialized view through
// pg_rewrite/pg_depend (transitively, deduplicated, self excluded) and rejects
// any relation dependency whose namespace leaves {pinned ∪ view schema}.
// Index/type/function entries can never appear here: only pg_class
// dependencies are collected.
func (g *pgBindingGate) stageViewDeps() error {
	seen := map[uint32]bool{}
	for _, ref := range g.refs {
		rel := g.byOID[ref.Identity.RelationOID]
		if rel.relkind != "v" && rel.relkind != "m" {
			continue
		}
		if seen[rel.oid] {
			continue // repeated references to one view expand it once
		}
		seen[rel.oid] = true
		if err := g.viewDeps(rel); err != nil {
			return err
		}
	}
	return nil
}

func (g *pgBindingGate) viewDeps(view *pgBoundRelation) error {
	rows, err := g.query(
		`WITH RECURSIVE dep(relid) AS (
		     SELECT d.refobjid
		       FROM pg_catalog.pg_depend d
		       JOIN pg_catalog.pg_rewrite rw ON rw.oid = d.objid
		      WHERE d.classid = 'pg_catalog.pg_rewrite'::pg_catalog.regclass
		        AND d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass
		        AND rw.ev_class = $1::pg_catalog.oid
		     UNION
		     SELECT d.refobjid
		       FROM dep
		       JOIN pg_catalog.pg_rewrite rw ON rw.ev_class = dep.relid
		       JOIN pg_catalog.pg_depend d ON d.objid = rw.oid
		      WHERE d.classid = 'pg_catalog.pg_rewrite'::pg_catalog.regclass
		        AND d.refclassid = 'pg_catalog.pg_class'::pg_catalog.regclass
		 )
		 SELECT dep.relid::pg_catalog.oid, c.relkind::text, n.nspname, c.relisshared
		   FROM dep
		   JOIN pg_catalog.pg_class c ON c.oid = dep.relid
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace`, view.oid)
	if err != nil {
		return err
	}
	allowed := map[string]bool{g.pinned: true, view.schema: true}
	defer rows.Close()
	for rows.Next() {
		var (
			depOID       uint32
			relkind, nsp string
			shared       bool
		)
		if err := rows.Scan(&depOID, &relkind, &nsp, &shared); err != nil {
			return g.fail(err)
		}
		if depOID == view.oid {
			continue
		}
		if !allowed[nsp] {
			return &pgsql.RejectError{Code: "query_dependency_not_approved", Message: "pgsql: relation dependency outside approved schemas"}
		}
		g.deps = append(g.deps, PGViewDependency{ViewOID: view.oid, RelationOID: depOID, Schema: nsp, RelKind: relkind})
		g.noteApproved(depOID, shared)
	}
	if err := rows.Err(); err != nil {
		return g.fail(err)
	}
	return nil
}

// stageInheritChildren collects recursive pg_inherits descendants of every
// approved parent (entities and view-dep relations): partition/inheritance
// expansion locks children at parse, so they belong to the approved set with
// recorded ownership edges.
func (g *pgBindingGate) stageInheritChildren() error {
	parentSet := map[uint32]bool{}
	for _, ref := range g.refs {
		parentSet[ref.Identity.RelationOID] = true
	}
	for _, d := range g.deps {
		parentSet[d.RelationOID] = true
	}
	// The navigation source is a gate-approved base relation too — its
	// partition children lock at parse like any referenced table.
	if g.navSource != nil {
		parentSet[g.navSource.oid] = true
	}
	parents := make([]int64, 0, len(parentSet))
	for oid := range parentSet {
		parents = append(parents, int64(oid))
	}
	if len(parents) == 0 {
		return nil
	}
	rows, err := g.query(
		`WITH RECURSIVE inh AS (
		     SELECT i.inhrelid::pg_catalog.oid AS oid, i.inhparent::pg_catalog.oid AS parent
		       FROM pg_catalog.pg_inherits i
		      WHERE i.inhparent::bigint = ANY($1::bigint[])
		     UNION ALL
		     SELECT i.inhrelid::pg_catalog.oid, i.inhparent::pg_catalog.oid
		       FROM pg_catalog.pg_inherits i
		       JOIN inh ON i.inhparent = inh.oid
		 )
		 SELECT inh.oid, inh.parent, c.relisshared
		   FROM inh
		   JOIN pg_catalog.pg_class c ON c.oid = inh.oid`, parents)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var child, parent uint32
		var shared bool
		if err := rows.Scan(&child, &parent, &shared); err != nil {
			return g.fail(err)
		}
		g.inherits = append(g.inherits, PGInheritEdge{ParentOID: parent, ChildOID: child})
		g.noteApproved(child, shared)
	}
	if err := rows.Err(); err != nil {
		return g.fail(err)
	}
	return nil
}

// stageEntityIndexes collects the indexes of every approved base relation
// (entities, view deps, and inheritance children): a query referencing a table
// locks all of its indexes in ACCESS SHARE at parse, so they are legitimate
// held locks and must be pre-approved, not mistaken for unexplained locks.
func (g *pgBindingGate) stageEntityIndexes() error {
	baseSet := map[uint32]bool{}
	for _, ref := range g.refs {
		baseSet[ref.Identity.RelationOID] = true
	}
	for _, d := range g.deps {
		baseSet[d.RelationOID] = true
	}
	for _, e := range g.inherits {
		baseSet[e.ChildOID] = true
	}
	// The bound navigation source's indexes are held at parse as well.
	if g.navSource != nil {
		baseSet[g.navSource.oid] = true
	}
	if len(baseSet) == 0 {
		return nil
	}
	bases := make([]int64, 0, len(baseSet))
	for oid := range baseSet {
		bases = append(bases, int64(oid))
	}
	rows, err := g.query(
		`SELECT i.indexrelid::pg_catalog.oid, i.indrelid::pg_catalog.oid, ic.relisshared
		   FROM pg_catalog.pg_index i
		   JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
		  WHERE i.indrelid::bigint = ANY($1::bigint[])`, bases)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var indexOID, tableOID uint32
		var shared bool
		if err := rows.Scan(&indexOID, &tableOID, &shared); err != nil {
			return g.fail(err)
		}
		g.indexes = append(g.indexes, PGIndexEdge{RelationOID: tableOID, IndexOID: indexOID})
		g.noteApproved(indexOID, shared)
	}
	if err := rows.Err(); err != nil {
		return g.fail(err)
	}
	return nil
}

// stageProbeWhitelist resolves the fixed probe catalog names to their
// (database, relation) identities. A missing catalog is an internal defect —
// the whitelist is a constant, not learned evidence. When the attempt carries
// a navigation binding the whitelist gains exactly pg_constraint — the
// verify-stage metadata probe locks it — never a blanket catalog allowlist.
func (g *pgBindingGate) stageProbeWhitelist() error {
	names := pgProbeCatalogNames
	if g.navigation != nil {
		names = append(append([]string(nil), pgProbeCatalogNames...), "pg_constraint")
	}
	rows, err := g.query(
		`SELECT c.relname, c.oid::pg_catalog.oid, c.relisshared, true AS is_table
		   FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		  WHERE n.nspname = 'pg_catalog'
		    AND c.relname = ANY($1::text[])
		 UNION ALL
		 SELECT ic.relname, ic.oid::pg_catalog.oid, ic.relisshared, false
		   FROM pg_catalog.pg_class ic
		   JOIN pg_catalog.pg_index i ON i.indexrelid = ic.oid
		   JOIN pg_catalog.pg_class t ON t.oid = i.indrelid
		   JOIN pg_catalog.pg_namespace tn ON tn.oid = t.relnamespace
		  WHERE tn.nspname = 'pg_catalog'
		    AND t.relname = ANY($1::text[])`, names)
	if err != nil {
		return err
	}
	foundTables := map[string]bool{}
	var probes []PGRelationIdentity
	defer rows.Close()
	for rows.Next() {
		var (
			name    string
			oid     uint32
			shared  bool
			isTable bool
		)
		if err := rows.Scan(&name, &oid, &shared, &isTable); err != nil {
			return g.fail(err)
		}
		if isTable {
			foundTables[name] = true
		}
		probes = append(probes, g.identityFor(oid, shared))
	}
	if err := rows.Err(); err != nil {
		return g.fail(err)
	}
	for _, name := range names {
		if !foundTables[name] {
			return errPGBindInternal
		}
	}
	sort.Slice(probes, func(i, j int) bool {
		if probes[i].DatabaseOID != probes[j].DatabaseOID {
			return probes[i].DatabaseOID < probes[j].DatabaseOID
		}
		return probes[i].RelationOID < probes[j].RelationOID
	})
	g.probes = probes
	return nil
}

// result assembles the deterministic gate output: RefID-keyed bindings plus
// the deduplicated, sorted approved identity set and the attempt resolver.
func (g *pgBindingGate) result() *PGBindResult {
	approved := map[PGRelationIdentity]bool{}
	for _, ref := range g.refs {
		approved[ref.Identity] = true
	}
	for id := range g.extraApproved {
		approved[id] = true
	}
	set := make([]PGRelationIdentity, 0, len(approved))
	for id := range approved {
		set = append(set, id)
	}
	sort.Slice(set, func(i, j int) bool {
		if set[i].DatabaseOID != set[j].DatabaseOID {
			return set[i].DatabaseOID < set[j].DatabaseOID
		}
		return set[i].RelationOID < set[j].RelationOID
	})
	sort.Slice(g.deps, func(i, j int) bool {
		if g.deps[i].ViewOID != g.deps[j].ViewOID {
			return g.deps[i].ViewOID < g.deps[j].ViewOID
		}
		return g.deps[i].RelationOID < g.deps[j].RelationOID
	})
	sort.Slice(g.inherits, func(i, j int) bool {
		if g.inherits[i].ParentOID != g.inherits[j].ParentOID {
			return g.inherits[i].ParentOID < g.inherits[j].ParentOID
		}
		return g.inherits[i].ChildOID < g.inherits[j].ChildOID
	})
	sort.Slice(g.indexes, func(i, j int) bool {
		if g.indexes[i].RelationOID != g.indexes[j].RelationOID {
			return g.indexes[i].RelationOID < g.indexes[j].RelationOID
		}
		return g.indexes[i].IndexOID < g.indexes[j].IndexOID
	})
	var navSource *PGRelationIdentity
	if g.navSource != nil {
		id := g.identityOf(g.navSource)
		navSource = &id
	}
	return &PGBindResult{
		Refs:             g.refs,
		DatabaseOID:      g.dbOID,
		Approved:         set,
		Dependencies:     g.deps,
		Inherits:         g.inherits,
		Indexes:          g.indexes,
		Probes:           g.probes,
		navigationSource: navSource,
		Resolver: &pgTxResolver{
			ctx:    g.ctx,
			tx:     g.tx,
			budget: g.budget,
			pinned: g.pinned,
			byName: g.byName,
			common: map[[2]uint32]uint32{},
			fail:   g.fail,
		},
	}
}

// pgTxResolver is the in-transaction pgsql resolver: Columns/ColumnMetadata
// are served only from touch-confirmed bound relations and CommonType from
// native probes — all under the same attempt budget and connection.
type pgTxResolver struct {
	ctx    context.Context
	tx     pgx.Tx
	budget pgAttemptBudget
	pinned string
	byName map[pgRelKey]*pgBoundRelation
	common map[[2]uint32]uint32
	fail   func(error) error
}

var (
	_ pgsql.ColumnResolver         = (*pgTxResolver)(nil)
	_ pgsql.ColumnMetadataResolver = (*pgTxResolver)(nil)
)

func (r *pgTxResolver) arm() error {
	if err := r.budget.arm(r.ctx, r.tx); err != nil {
		return r.fail(err)
	}
	return nil
}

// bound maps a caller (schema, name) to the bound set: "" means the pinned
// schema per the ColumnResolver contract, any other schema keeps its value.
// A name outside the bound set is an evidence defect — internal failure,
// never a catalog lookup and never a user-facing not-found.
func (r *pgTxResolver) bound(schema, name string) (*pgBoundRelation, error) {
	if schema == "" {
		schema = r.pinned
	}
	rel, ok := r.byName[pgRelKey{schema: schema, name: name}]
	if !ok {
		return nil, fmt.Errorf("pgsql: resolver has no bound relation for this name: %w", pgsql.ErrTypeResolutionUnavailable)
	}
	return rel, nil
}

// Columns returns column names in attnum order for a bound relation.
func (r *pgTxResolver) Columns(schema, name string) ([]string, error) {
	rel, err := r.bound(schema, name)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rel.columns))
	for i, c := range rel.columns {
		out[i] = c.Name
	}
	return out, nil
}

// ColumnMetadata returns the locked attribute map for a bound relation:
// attnum-ordered live columns with original attribute numbers, type OIDs, and
// typmods preserved — no truncation, no display-model filtering.
func (r *pgTxResolver) ColumnMetadata(schema, name string) ([]pgsql.ColumnMetadata, error) {
	rel, err := r.bound(schema, name)
	if err != nil {
		return nil, err
	}
	return rel.columns, nil
}

// CommonType returns PostgreSQL's own common-type verdict for two type OIDs —
// the same select_common_type a USING merge applies — probed natively on the
// attempt connection. The format_type names are never trusted: the probe
// reports which type each side actually bound and both must still equal the
// input OIDs, or the answer is evidence-unavailable rather than a guess.
func (r *pgTxResolver) CommonType(leftOID, rightOID uint32) (uint32, error) {
	if leftOID == rightOID {
		return leftOID, nil
	}
	key := [2]uint32{leftOID, rightOID}
	if v, ok := r.common[key]; ok {
		return v, nil
	}
	if err := r.arm(); err != nil {
		return 0, err
	}
	var lt, rt string
	if err := r.tx.QueryRow(r.ctx,
		`SELECT pg_catalog.format_type($1::pg_catalog.oid, NULL),
		        pg_catalog.format_type($2::pg_catalog.oid, NULL)`,
		leftOID, rightOID).Scan(&lt, &rt); err != nil {
		return 0, r.fail(err)
	}
	probe := fmt.Sprintf(
		`SELECT pg_catalog.pg_typeof((SELECT l.id FROM (SELECT NULL::%s AS id) AS l LIMIT 0))::pg_catalog.oid,
		        pg_catalog.pg_typeof((SELECT r.id FROM (SELECT NULL::%s AS id) AS r LIMIT 0))::pg_catalog.oid,
		        pg_catalog.pg_typeof((SELECT j.id FROM ((SELECT NULL::%s AS id) AS l
		                                       JOIN (SELECT NULL::%s AS id) AS r
		                                       USING (id)) AS j LIMIT 0))::pg_catalog.oid`,
		lt, rt, lt, rt)
	if err := r.arm(); err != nil {
		return 0, err
	}
	var boundL, boundR, merged uint32
	if err := r.tx.QueryRow(r.ctx, probe).Scan(&boundL, &boundR, &merged); err != nil {
		return 0, r.fail(err)
	}
	if boundL != leftOID || boundR != rightOID {
		return 0, fmt.Errorf("pgsql: common-type probe rebound %d/%d to %d/%d: %w",
			leftOID, rightOID, boundL, boundR, pgsql.ErrTypeResolutionUnavailable)
	}
	if merged == 0 {
		return 0, fmt.Errorf("pgsql: common-type probe returned no verdict: %w", pgsql.ErrTypeResolutionUnavailable)
	}
	r.common[key] = merged
	return merged, nil
}
