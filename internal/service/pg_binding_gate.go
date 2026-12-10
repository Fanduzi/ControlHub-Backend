// Package service binds governed PostgreSQL entity references inside the
// attempt transaction and exposes the attempt-scoped metadata resolver.
package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/fan/controlhub/internal/pgsql"
)

// errPGBindInternal is the fixed internal failure for the binding gate. Driver
// text, DSNs, and server error detail never surface — a gate failure is not a
// user-facing query verdict. errors.Is(ErrQueryBackendFailure) stays true.
var errPGBindInternal = fmt.Errorf("%w: pg binding gate", ErrQueryBackendFailure)

// pgProbeCatalogNames is the FIXED whitelist of catalog relations the gate's
// own probes can lock — including each listed table's indexes, since a catalog
// scan may lock whichever index the planner picks. It is never derived from
// observed locks — the set-audit layer compares held locks against exactly
// this resolved list plus approved bindings.
var pgProbeCatalogNames = []string{
	"pg_database",
	"pg_class",
	"pg_namespace",
	"pg_attribute",
	"pg_depend",
	"pg_rewrite",
	"pg_inherits",
	"pg_index",
	"pg_auth_members",
	"pg_authid",
	"pg_type",
	// pg_locks: the attempt's own virtualtransaction identity probe reads it
	// inside the execution transaction and holds its lock until rollback.
	"pg_locks",
}

// PGRelationIdentity is the lock-audit identity of one relation: (database
// OID, relation OID). Shared catalogs (pg_class.relisshared) use database 0,
// matching how pg_locks attributes their locks.
type PGRelationIdentity struct {
	DatabaseOID uint32
	RelationOID uint32
}

// PGBoundRef is one original entity occurrence bound inside the attempt
// transaction, keyed by the guard's original RefID. Two occurrences naming the
// same relation share physical metadata through the gate's caches but stay
// distinct BoundRef records.
type PGBoundRef struct {
	RefID  pgsql.RefID
	Schema string // effective schema: pinned for unqualified entities
	Name   string
	// CatalogName is the locked pg_class.relname — the canonical object key
	// disclosure policy lookup needs (user spelling may differ by folding).
	CatalogName    string
	Identity       PGRelationIdentity // lock-audit identity (database 0 when relisshared)
	RelTypeOID     uint32             // pg_class.reltype — expected witness DataTypeOID
	RelKind        string             // pg_class.relkind as text
	TouchConfirmed bool               // the touch FD self-witness matched RelTypeOID
	Columns        []pgsql.ColumnMetadata
}

// PGViewDependency records one view→relation dependency edge: view ViewOID
// expands (transitively, via pg_rewrite/pg_depend) to relation RelationOID.
type PGViewDependency struct {
	ViewOID     uint32
	RelationOID uint32
	Schema      string
	RelKind     string
}

// PGInheritEdge records one pg_inherits parent→child edge inside the approved
// set, so a later audit can explain a held child lock by ownership.
type PGInheritEdge struct {
	ParentOID uint32
	ChildOID  uint32
}

// PGIndexEdge records one table→index edge inside the approved set: parsing
// any reference to a table locks all of its indexes in ACCESS SHARE, so a held
// index lock is legitimate exactly when its table is approved.
type PGIndexEdge struct {
	RelationOID uint32
	IndexOID    uint32
}

// PGBindResult is the gate output the executor's rewrite and audit stages
// consume. Resolver answers Columns/ColumnMetadata from locked attribute maps
// and CommonType from live probes; it is valid only inside this attempt.
type PGBindResult struct {
	Refs         map[pgsql.RefID]*PGBoundRef
	DatabaseOID  uint32
	Approved     []PGRelationIdentity // entities ∪ view deps ∪ inherit children ∪ their indexes, deduplicated
	Dependencies []PGViewDependency   // view→dep edges within the boundary
	Inherits     []PGInheritEdge      // pg_inherits edges for held-lock attribution
	Indexes      []PGIndexEdge        // table→index edges for held-lock attribution
	Probes       []PGRelationIdentity // fixed probe whitelist identities
	Resolver     pgsql.ColumnResolver // also implements pgsql.ColumnMetadataResolver
	// navigationSource is the required-lock identity of the navigation
	// entry's source relation — nil for ordinary/saved attempts. The lock
	// audit must see its ACCESS SHARE still held; it never widens Approved
	// as a generic caller-writable list.
	navigationSource *PGRelationIdentity
}

// PGBindInput bundles the gate inputs. The caller owns the transaction and
// must have already applied the G4 session settings (BEGIN READ ONLY,
// search_path="<pinned>,pg_catalog", TimeZone='UTC', an initial
// statement_timeout). The gate never starts/commits/rolls back the tx and
// never touches the pool.
type PGBindInput struct {
	Tx           pgx.Tx
	Database     string
	PinnedSchema string
	Guard        *pgsql.GuardResult
	// requirePinnedSchema makes stagePinnedUsage unconditional: callers
	// whose entry pins the execution schema by contract (saved statements,
	// navigation) prove existence/USAGE even for constant or fully
	// qualified statements. The ordinary entry never sets it.
	requirePinnedSchema bool
	// navigation is the optional prepared related-record FK binding — set
	// only by the navigation entry. The gate then binds the source relation
	// through the same physical pipeline (no synthetic RefID), proves the
	// target's guard ref is exactly the generated qualified reference, and
	// re-runs the fixed metadata probe on this same transaction — any remap
	// is query_binding_mismatch before the user statement is sent.
	navigation *pgNavigationBinding
}

// PGBind runs the in-transaction binding gate. On success the result's Refs
// hold one BoundRef per entity RefID (CTE use sites are not bound) and every
// listed relation holds its ACCESS SHARE lock until the caller rolls back.
// Controlled rejections come back as *pgsql.RejectError; a spent or canceled
// budget comes back as ErrQueryTimeout or context.Canceled; anything else is
// an internal failure wrapped by errPGBindInternal.
func PGBind(ctx context.Context, in PGBindInput) (*PGBindResult, error) {
	budget, err := pgAttemptBudgetFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return newPGBindingGate(ctx, in, budget).run()
}

func newPGBindingGate(ctx context.Context, in PGBindInput, budget pgAttemptBudget) *pgBindingGate {
	return &pgBindingGate{
		ctx:                 ctx,
		tx:                  in.Tx,
		database:            in.Database,
		pinned:              in.PinnedSchema,
		guard:               in.Guard,
		budget:              budget,
		requirePinnedSchema: in.requirePinnedSchema,
		navigation:          in.navigation,
		byName:              map[pgRelKey]*pgBoundRelation{},
		byOID:               map[uint32]*pgBoundRelation{},
		refs:                map[pgsql.RefID]*PGBoundRef{},
		extraApproved:       map[PGRelationIdentity]bool{},
	}
}

type pgRelKey struct {
	schema, name string
}

// pgBoundRelation is the physical record one or more BoundRefs may share.
type pgBoundRelation struct {
	oid     uint32
	reltype uint32
	relkind string
	shared  bool
	schema  string // canonical nspname confirmed at resolve time
	name    string // canonical relname from the same locked row
	columns []pgsql.ColumnMetadata
}

type pgBindingGate struct {
	ctx                 context.Context
	tx                  pgx.Tx
	database            string
	pinned              string
	guard               *pgsql.GuardResult
	budget              pgAttemptBudget
	requirePinnedSchema bool
	// navigation is the prepared FK binding (nil for ordinary/saved);
	// navSource is the source relation's own bound physical record once
	// stageNavigationBindSource proves it.
	navigation *pgNavigationBinding
	navSource  *pgBoundRelation

	dbOID         uint32
	byName        map[pgRelKey]*pgBoundRelation
	byOID         map[uint32]*pgBoundRelation
	refs          map[pgsql.RefID]*PGBoundRef
	extraApproved map[PGRelationIdentity]bool // deps/inherit children/indexes, keyed by their own relisshared
	deps          []PGViewDependency
	inherits      []PGInheritEdge
	indexes       []PGIndexEdge
	probes        []PGRelationIdentity

	// afterEntityResolve is a test-only seam letting integration tests
	// interleave a controlled fault (e.g. a namespace swap) between name
	// resolution and the self-proof touch. Production leaves it nil.
	afterEntityResolve func()
}

func (g *pgBindingGate) run() (*PGBindResult, error) {
	if g.tx == nil || g.guard == nil || g.database == "" || g.pinned == "" {
		return nil, errPGBindInternal
	}
	for _, step := range []func() error{
		g.stageDatabaseIdentity,
		g.stagePinnedUsage,
		g.stageEntityBind,
		g.stageNavigationBindSource,
		g.stageAttributes,
		g.stageNavigationVerify,
		g.stageViewDeps,
		g.stageInheritChildren,
		g.stageEntityIndexes,
		g.stageProbeWhitelist,
	} {
		if err := step(); err != nil {
			return nil, err
		}
	}
	return g.result(), nil
}

// query arms the remaining budget and runs one probe statement. The caller
// must drain and close the returned rows before the next statement.
func (g *pgBindingGate) query(sql string, args ...any) (pgx.Rows, error) {
	return g.queryStage(nil, sql, args...)
}

// queryStage is query with a stage-specific classifier: the stage sees the
// raw driver error while it is still typed, before fail redacts it.
func (g *pgBindingGate) queryStage(classify func(error) error, sql string, args ...any) (pgx.Rows, error) {
	if err := g.arm(); err != nil {
		return nil, err
	}
	rows, err := g.tx.Query(g.ctx, sql, args...)
	if err != nil {
		return nil, g.failStage(err, classify)
	}
	return rows, nil
}

// row arms the remaining budget and returns a single-row probe handle. Scan
// errors still go through fail at the call site.
func (g *pgBindingGate) row(sql string, args ...any) (pgx.Row, error) {
	if err := g.arm(); err != nil {
		return nil, err
	}
	return g.tx.QueryRow(g.ctx, sql, args...), nil
}

func (g *pgBindingGate) arm() error {
	if err := g.budget.arm(g.ctx, g.tx); err != nil {
		return g.fail(err)
	}
	return nil
}

// fail maps an error onto the frozen terminal vocabulary: ctx cancellation is
// authoritative for cancelled-vs-timeout, SQLSTATE 57014 and deadline both
// classify timeout, RejectError passes through, and everything else is the
// fixed internal failure — driver text never leaks.
func (g *pgBindingGate) fail(err error) error {
	return g.failStage(err, nil)
}

// failStage is fail plus one hook: after the ctx check (cancellation and
// deadline stay authoritative) the stage classifier may map a still-typed
// driver error onto its controlled verdict before it is redacted to internal.
func (g *pgBindingGate) failStage(err error, classify func(error) error) error {
	if err == nil {
		return nil
	}
	var re *pgsql.RejectError
	if errors.As(err, &re) {
		return re
	}
	if cerr := g.ctx.Err(); cerr != nil {
		if errors.Is(cerr, context.Canceled) {
			return context.Canceled
		}
		return ErrQueryTimeout
	}
	if classify != nil {
		if classified := classify(err); classified != nil {
			return classified
		}
	}
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return ErrQueryTimeout
	case errors.Is(err, ErrQueryTimeout), errors.Is(err, ErrQueryBackendFailure):
		return err // already a classified sentinel — pass through
	case isPGQueryCanceled(err):
		return ErrQueryTimeout
	default:
		return errPGBindInternal
	}
}

// classifyPGRelationAccess is the classifier for statements that name a user
// relation: undefined table/schema or denied access means the object is
// invisible to this account at this stage — the frozen not-found verdict.
func classifyPGRelationAccess(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return nil
	}
	switch pgErr.Code {
	case "42P01", "3F000", "42501":
		return &pgsql.RejectError{Code: "query_object_not_found", Message: "pgsql: relation not found"}
	}
	return nil
}

// classifyPGNameRemap is the recheck stage's verdict: a name that resolved a
// moment ago and now fails with a relation-access error moved out from under
// the binding — the bound object stands proven, so this is a name mismatch.
func classifyPGNameRemap(err error) error {
	if classifyPGRelationAccess(err) != nil {
		return &pgsql.RejectError{Code: "query_binding_mismatch", Message: "pgsql: relation name remapped during binding"}
	}
	return nil
}

// identityFor derives the lock-audit identity from the relation's own
// pg_class.relisshared — every relation entering Approved (bound entity, view
// dep, inherit child, or index) goes through here so a shared object always
// carries database 0, matching how pg_locks attributes its lock.
func (g *pgBindingGate) identityFor(oid uint32, shared bool) PGRelationIdentity {
	id := PGRelationIdentity{DatabaseOID: g.dbOID, RelationOID: oid}
	if shared {
		id.DatabaseOID = 0
	}
	return id
}

func (g *pgBindingGate) identityOf(rel *pgBoundRelation) PGRelationIdentity {
	return g.identityFor(rel.oid, rel.shared)
}

// noteApproved records a derived relation's audit identity — the caller
// supplies relisshared read alongside the OID, never a guessed database.
func (g *pgBindingGate) noteApproved(oid uint32, shared bool) {
	g.extraApproved[g.identityFor(oid, shared)] = true
}

// stageDatabaseIdentity confirms the transaction's current_database() matches
// the caller-resolved database and records its OID for lock identities.
func (g *pgBindingGate) stageDatabaseIdentity() error {
	row, err := g.row(
		`SELECT d.datname, d.oid::pg_catalog.oid
		   FROM pg_catalog.pg_database d
		  WHERE d.datname = pg_catalog.current_database()`)
	if err != nil {
		return err
	}
	var name string
	var oid uint32
	if err := row.Scan(&name, &oid); err != nil {
		return g.fail(err)
	}
	if name != g.database {
		// The caller bound the transaction to a different database than the
		// connection row promised — a configuration defect, not a query verdict.
		return errPGBindInternal
	}
	g.dbOID = oid
	return nil
}

// stagePinnedUsage checks the pinned schema when unqualified entity
// references exist (they would resolve there) — or unconditionally when the
// entry requires the pinned schema as part of its execution context
// (saved/navigation entries, never the ordinary path): a missing pinned
// schema is schema_not_found, an unusable one is query_schema_not_usable.
func (g *pgBindingGate) stagePinnedUsage() error {
	unqualified := g.requirePinnedSchema
	for _, r := range g.guard.Refs {
		if r.Kind == pgsql.RefEntity {
			unqualified = true
			break
		}
	}
	if !unqualified {
		return nil
	}
	row, err := g.row(
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`, g.pinned)
	if err != nil {
		return err
	}
	var exists bool
	if err := row.Scan(&exists); err != nil {
		return g.fail(err)
	}
	if !exists {
		return &pgsql.RejectError{Code: "schema_not_found", Message: "pgsql: pinned schema does not exist"}
	}
	// has_schema_privilege itself raises 3F000 on a missing name — only run it
	// once existence is proven.
	usageRow, err := g.row(
		`SELECT COALESCE(pg_catalog.has_schema_privilege($1, 'USAGE'), false)`, g.pinned)
	if err != nil {
		return err
	}
	var usage bool
	if err := usageRow.Scan(&usage); err != nil {
		return g.fail(err)
	}
	if !usage {
		return &pgsql.RejectError{Code: "query_schema_not_usable", Message: "pgsql: pinned schema is not usable for this account"}
	}
	return nil
}

// stageEntityBind resolves and self-proofs every entity reference in RefID
// order. CTE references are use sites only — never resolved as relations.
func (g *pgBindingGate) stageEntityBind() error {
	for _, ref := range g.guard.Refs {
		if ref.Kind == pgsql.RefCTE {
			continue
		}
		if err := g.bindEntity(ref); err != nil {
			return err
		}
	}
	return nil
}

func (g *pgBindingGate) bindEntity(ref pgsql.RangeVarRef) error {
	if ref.Catalog != "" && ref.Catalog != g.database {
		return &pgsql.RejectError{Code: "query_object_not_found", Message: "pgsql: cross-database reference"}
	}
	schema := ref.Schema
	if ref.Kind == pgsql.RefEntity {
		schema = g.pinned
	}
	rel, err := g.bindPhysicalRelation(schema, ref.Name)
	if err != nil {
		return err
	}
	g.refs[ref.RefID] = &PGBoundRef{
		RefID:          ref.RefID,
		Schema:         rel.schema,
		Name:           ref.Name,
		CatalogName:    rel.name,
		Identity:       g.identityOf(rel),
		RelTypeOID:     rel.reltype,
		RelKind:        rel.relkind,
		TouchConfirmed: true,
	}
	return nil
}

// bindPhysicalRelation resolves one (schema, name) pair to its physical
// record: canonical to_regclass resolution, the self-proof touch whose
// FieldDescription DataTypeOID must equal the resolved reltype, the
// supplementary name recheck, and the (schema, name)/OID caches. This is the
// same algorithm entity binding always ran — the navigation source binds
// through it too, with no synthetic RefID.
func (g *pgBindingGate) bindPhysicalRelation(schema, name string) (*pgBoundRelation, error) {
	canonical := pgQualifiedName(schema, name)

	row, err := g.row(
		`SELECT c.oid::pg_catalog.oid, c.reltype::pg_catalog.oid, c.relkind::text,
		        c.relisshared, n.nspname, c.relname
		   FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		  WHERE c.oid = pg_catalog.to_regclass($1)`, canonical)
	if err != nil {
		return nil, err
	}
	var (
		oid, reltype uint32
		relkind      string
		shared       bool
		nspname      string
		relname      string
	)
	if err := row.Scan(&oid, &reltype, &relkind, &shared, &nspname, &relname); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &pgsql.RejectError{Code: "query_object_not_found", Message: "pgsql: relation not found"}
		}
		// to_regclass checks schema USAGE itself: an inaccessible schema
		// makes the object invisible to this account.
		return nil, g.failStage(err, classifyPGRelationAccess)
	}

	if g.afterEntityResolve != nil {
		g.afterEntityResolve()
	}

	touchOID, err := g.touch(schema, name)
	if err != nil {
		return nil, err
	}
	if touchOID != reltype {
		// The touch self-witness bound a different composite type than the
		// gate-resolved relation — the name moved between resolution and lock.
		return nil, &pgsql.RejectError{Code: "query_binding_mismatch", Message: "pgsql: touch bound an unexpected relation"}
	}

	// Supplementary name re-check: it can only report the name already moved
	// (a stale syscache answer still equals the expected OID); it never
	// substitutes for the touch's own FD proof.
	recheck, err := g.row(
		`SELECT (pg_catalog.to_regclass($1))::pg_catalog.oid`, canonical)
	if err != nil {
		return nil, err
	}
	var again *uint32
	if err := recheck.Scan(&again); err != nil {
		return nil, g.failStage(err, classifyPGNameRemap)
	}
	if again == nil || *again != oid {
		return nil, &pgsql.RejectError{Code: "query_binding_mismatch", Message: "pgsql: relation name remapped during binding"}
	}

	key := pgRelKey{schema: schema, name: name}
	rel, dup := g.byName[key]
	if !dup {
		rel = &pgBoundRelation{oid: oid, reltype: reltype, relkind: relkind, shared: shared, schema: nspname, name: relname}
		g.byName[key] = rel
		g.byOID[oid] = rel
	} else if rel.oid != oid || rel.reltype != reltype {
		// Same (schema, name) produced an incompatible record — fail loud
		// instead of picking one or silently overwriting.
		return nil, errPGBindInternal
	}
	return rel, nil
}

// stageNavigationBindSource binds the navigation entry's source relation
// through the same physical pipeline as any entity — resolve, self-proof
// touch, recheck, cache — but records no RefID: the source is the gate's own
// required lock, not a user statement reference. Its ACCESS SHARE is the
// lock that makes the verify-stage metadata recheck a locked re-proof, and
// it enters the audit's required set via PGBindResult.navigationSource.
func (g *pgBindingGate) stageNavigationBindSource() error {
	if g.navigation == nil {
		return nil
	}
	rel, err := g.bindPhysicalRelation(g.navigation.source.schema, g.navigation.source.name)
	if err != nil {
		return err
	}
	g.navSource = rel
	// The source's own physical record enters the approved set by identity,
	// so held source locks (and its indexes'/children's) are explainable.
	g.noteApproved(rel.oid, rel.shared)
	return nil
}

// stageNavigationVerify re-proves the prepared FK mapping under the locks
// this transaction now holds: the guard must name exactly the generated
// qualified target reference, that ref's bound record and the bound source
// record must match the prepared identities, and the fixed metadata probe —
// re-run on this same transaction — must return the identical mapping
// (constraint OID, both physical identities, ordered column pairs). Any
// remap between preparation and now is query_binding_mismatch: the rejected
// attempt terminates keyed, and the user statement is never sent.
func (g *pgBindingGate) stageNavigationVerify() error {
	nav := g.navigation
	if nav == nil {
		return nil
	}
	mismatch := &pgsql.RejectError{Code: "query_binding_mismatch", Message: "pgsql: navigation binding changed since preparation"}

	if len(g.guard.Refs) != 1 {
		return mismatch
	}
	ref := g.guard.Refs[0]
	if ref.Kind != pgsql.RefQualified || ref.Schema != nav.target.schema || ref.Name != nav.target.name || ref.Catalog != "" {
		return mismatch
	}
	bound := g.refs[ref.RefID]
	if bound == nil ||
		bound.Identity.RelationOID != nav.target.oid || bound.RelTypeOID != nav.target.reltype ||
		bound.Schema != nav.target.schema || bound.CatalogName != nav.target.name ||
		bound.RelKind != nav.target.kind {
		return mismatch
	}
	if g.navSource == nil ||
		g.navSource.oid != nav.source.oid || g.navSource.reltype != nav.source.reltype ||
		g.navSource.schema != nav.source.schema || g.navSource.name != nav.source.name ||
		g.navSource.relkind != nav.source.kind {
		return mismatch
	}

	rows, err := g.query(pgNavigationMetadataSQL, nav.source.schema, nav.source.name, nav.fkName)
	if err != nil {
		return err
	}
	fresh, err := readPGNavigationBinding(rows, nav.fkName)
	if err != nil {
		var re *pgsql.RejectError
		if errors.As(err, &re) {
			return re
		}
		if cerr := g.ctx.Err(); cerr != nil {
			return g.fail(cerr)
		}
		return g.fail(err)
	}
	if fresh == nil || !fresh.sameAs(nav) || fresh.databaseOID != g.dbOID {
		return mismatch
	}
	return nil
}

// touch runs the self-proof touch and returns the FD's DataTypeOID. The
// FieldDescriptions slice aliases the connection buffer, so the OID is copied
// before the rows are drained and closed. Both error exits — the initial
// query call and the row-read phase — share the relation-access classifier:
// pgx can surface a server error at either point.
func (g *pgBindingGate) touch(schema, name string) (uint32, error) {
	stmt := fmt.Sprintf(
		`SELECT CASE WHEN FALSE THEN "__chub_lock".* END
		   FROM %s.%s AS "__chub_lock" LIMIT 0`,
		pgQuoteIdent(schema), pgQuoteIdent(name))
	rows, err := g.queryStage(classifyPGRelationAccess, stmt)
	if err != nil {
		return 0, err
	}
	fds := rows.FieldDescriptions()
	oids := make([]uint32, len(fds))
	for i, fd := range fds {
		oids[i] = fd.DataTypeOID
	}
	for rows.Next() {
	}
	drainErr := rows.Err()
	rows.Close()
	if drainErr != nil {
		return 0, g.failStage(drainErr, classifyPGRelationAccess)
	}
	if len(oids) != 1 {
		return 0, errPGBindInternal
	}
	return oids[0], nil
}

// pgQualifiedName renders "<schema>"."<name>" for to_regclass; pgQuoteIdent
// mirrors the deparser's quoting so unusual identifiers stay exact.
func pgQualifiedName(schema, name string) string {
	return pgQuoteIdent(schema) + "." + pgQuoteIdent(name)
}

func pgQuoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}
