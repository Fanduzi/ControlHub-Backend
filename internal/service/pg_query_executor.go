// Package service runs the governed PostgreSQL execution attempt end to end.
package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fan/controlhub/internal/pgsql"
)

// errPGExecInternal is the fixed internal failure for the governed executor.
// Driver text, DSNs, SQL text, and cell values never surface. It stays
// errors.Is-compatible with ErrQueryBackendFailure.
var errPGExecInternal = fmt.Errorf("%w: pg governed executor", ErrQueryBackendFailure)

const (
	// pgExecCleanupWindow bounds the detached cleanup context used for
	// ROLLBACK and resource release — short, independent of the caller's
	// already-spent context.
	pgExecCleanupWindow = 2 * time.Second

	// pgMaxResultColumns and pgMaxResultBytes bound the attempt's private
	// result buffer. They match the shared spec caps the MySQL executor
	// already enforces (100 columns, 1 MiB total payload); the later T8
	// result contract applies its own per-cell truncation downstream.
	pgMaxResultColumns = 100
	pgMaxResultBytes   = 1 << 20

	// The public column cap is a user-output bound — internal witness
	// overhead is not user output. The transport still carries its own
	// explainable bound: public cap plus a fixed witness allowance, so a
	// 100-column public result with witnesses is legal while a pathological
	// record set cannot materialize unbounded transport width.
	pgMaxWitnessColumns   = 128
	pgMaxTransportColumns = pgMaxResultColumns + pgMaxWitnessColumns
)

// PGExecuteInput bundles the caller-resolved governed execution inputs. The
// caller supplies the T2-validated connection config and the resolved
// database/pinned schema — this entry never re-parses DSNs, never reads
// environment for identity, and never derives a default schema.
type PGExecuteInput struct {
	ConnConfig   *pgx.ConnConfig
	Database     string
	PinnedSchema string
	Statement    string
	Page         pgsql.PageOptions
	Timeout      time.Duration // caller-resolved attempt budget (non-prod 5s / prod 3s)
	// parameters is the optional private trusted parameter plan — produced
	// only through the closed-source producers (template compiler and
	// navigation builder). Nil keeps the ordinary unbound path where
	// no ParamRef may exist in the statement at all.
	parameters *pgParameterPlan
	// navigation is the optional prepared related-record FK binding —
	// non-nil only for the navigation entry kind, alongside a
	// navigation-sourced plan whose locator count matches the pair list.
	// The attempt snapshots it independently and the binding gate re-proves
	// the entire mapping under held locks before any user SQL.
	navigation *pgNavigationBinding
	// requirePinnedSchema strengthens the binding gate for the saved/
	// navigation entries: the pinned schema's existence and USAGE are
	// proven inside the real transaction even when every reference is
	// already qualified or the statement touches no relation at all — a
	// saved statement pins its execution context by contract, not by
	// incidental reference. The ordinary entry leaves this unset.
	requirePinnedSchema bool
	observeLockWait     bool
	// PoolCache enables bounded target pool reuse when provided by serverboot.
	// Nil preserves per-attempt OpenPostgresPool isolation for direct callers.
	PoolCache *TargetPoolCache
}

// PGResultColumn is one delivered public column: G7 type identity plus the
// FD-level origin metadata later disclosure/policy stages consume.
type PGResultColumn struct {
	Name         string
	DatabaseType string // pg type name via the connection TypeMap, or a stable unrecognized marker
	DataTypeOID  uint32
	TypeModifier int32
	TableOID     uint32
	AttrNum      int16
}

// PGVerifiedResult is the internal execution output after both verification
// layers pass. Rows carry database-native text: nil is SQL NULL, a non-nil
// empty string is a zero-length value — the two never collapse; each public
// cell is the ≤8192-byte contract prefix and CellTruncated is its
// public-coordinate flag matrix over exactly the delivered rows. Refs,
// PublicProofs, Sources, and BoundRefs preserve the provenance a later
// disclosure stage needs; nothing here can resume a query.
type PGVerifiedResult struct {
	Columns       []PGResultColumn
	Rows          [][]*string
	CellTruncated [][]bool
	Page          pgsql.PageResult
	// FetchCount is the execution-window fact: the LIMIT literal the
	// rewritten statement actually carried (sentinel-inclusive, 0 for a
	// LIMIT 0 window). It is distinct from the page row count and the
	// server-owned row budget.
	FetchCount   int64
	Refs         []pgsql.RangeVarRef
	PublicProofs []pgsql.PublicColumnProof
	Sources      map[pgsql.SourceOccurrenceID]pgsql.SourceOccurrence
	BoundRefs    map[pgsql.RefID]*PGBoundRef
}

// pgExecAttempt owns every resource of one governed attempt: the execution
// pool/connection/transaction, the independent observation pool/connection,
// the binding record, the copied FieldDescriptions, and the private row
// buffer. Nothing escapes until both verification layers pass and cleanup
// completes; close() is the single convergence point for every exit path.
type pgExecAttempt struct {
	ctx      context.Context
	budget   pgAttemptBudget
	cfg      *pgx.ConnConfig
	database string
	pinned   string

	execPool    *pgxpool.Pool
	poolCache   *TargetPoolCache
	poolRelease func()
	execConn    *pgxpool.Conn
	tx          pgx.Tx

	backendPID   int32
	backendStart time.Time // this backend session's start — disambiguates pid reuse
	virtualXID   string

	obsPool *pgxpool.Pool
	obsConn *pgxpool.Conn

	bind    *PGBindResult
	derived []PGRelationIdentity // toast-attributed identities beyond the gate's set
	fds     []pgconn.FieldDescription
	rows    [][]*string

	// parameters is the attempt-owned snapshot of the caller's trusted
	// parameter plan; paramValues is its owned transport encoding — a
	// non-nil []byte per bound value, never caller storage. navigation is
	// the attempt-owned snapshot of the prepared FK binding (nil for the
	// ordinary and saved entries).
	parameters  *pgParameterPlan
	paramValues [][]byte
	navigation  *pgNavigationBinding

	// T10-B attempt facts: the furthest stage reached, what the transport
	// knows about the user statement's remote fate, and the scalar evidence
	// record handed to orchestration on every exit path.
	stage    PGAttemptStage
	stmtFate pgStmtFate
	evidence PGAttemptEvidence

	// parameterDescribeSent records that the provenance Parse/Describe of
	// the original statement was dispatched to the driver — a
	// transmission fact separate from the result statement's remote fate,
	// cleared only when the driver positively proves pre-send.
	parameterDescribeSent bool
}

// pgExecAfterBindHook is a test-only seam mirroring the gate's
// afterEntityResolve: it runs inside the attempt transaction after binding
// (and derived-identity collection) so integration tests can interleave a
// controlled fault — an extra lock for the mismatch audit or a blocked-DDL
// barrier — while the approved locks are held. Production leaves it nil.
var pgExecAfterBindHook func(ctx context.Context, tx pgx.Tx) error

// pgExecAfterMaterializeHook is a second test-only seam, invoked after the
// transport reader has closed and before position verification. A probe
// statement run on the same connection here would corrupt any
// FieldDescription/cell slice that still aliased pgx buffers — the attempt's
// copies must survive it for verification to pass.
var pgExecAfterMaterializeHook func(ctx context.Context, tx pgx.Tx) error

// pgExecPostRewriteHook is a third test-only seam between rewrite output and
// the pre-execution expected-layout check. It may mutate the expected
// records to model a fault inside the record set itself — the pre-check must
// then stop ExecParams, or the post-check must catch a consistent lie.
var pgExecPostRewriteHook func(rw *pgsql.RewriteResult) error

// pgExecAfterAuditHook runs after the lock audit verifies and before the
// result is projected — the point a cleanup-stage fault can still prove
// that verified data is never delivered when teardown fails.
var pgExecAfterAuditHook func(ctx context.Context, tx pgx.Tx) error

// pgExecAfterAcquireHook is a test-only seam fired once the execution
// connection is acquired, immediately before BEGIN — it simulates a caller
// cancellation landing between connection acquisition and transaction
// setup. Production leaves it nil.
var pgExecAfterAcquireHook func(ctx context.Context)

// pgExecPreIdentityHook is a test-only seam fired inside
// readTransactionIdentity after the statement budget is armed and before
// the identity SELECT — it simulates a caller cancellation landing during
// session/identity setup. Production leaves it nil.
var pgExecPreIdentityHook func(ctx context.Context)

// pgExecPreSendHook is a test-only seam fired inside executeAndMaterialize
// after the statement budget is armed and immediately before the transport
// dispatch — it simulates a caller cancellation landing in the gap between
// a successful arm and the driver send. Production leaves it nil.
var pgExecPreSendHook func(ctx context.Context)

// pgExecObserverConfig lets a test mutate the validated ConnConfig before
// the independent observation pool is built — the only way to make the
// observer's dial fail on a real server while the execution side stays
// perfectly healthy.
var pgExecObserverConfig func(*pgx.ConnConfig) *pgx.ConnConfig

// pgExecDisableDerived skips the TOAST ownership edge collection in tests so
// a held toast lock proves the explanation branch is load-bearing instead of
// silently passing as "not held".
var pgExecDisableDerived bool

// pgExecObserverSQL wraps the observer's fixed pg_locks statement in tests
// (e.g. a sleep-injected variant) so a real second-connection query can be
// stalled mid-flight while the production path keeps the original SQL.
var pgExecObserverSQL func(orig string) string

// pgExecTransportCalls counts RESULT ExecParams invocations — the seam sits
// immediately before the user result statement is sent, so a test can prove
// malformed expected records stopped the wire rather than merely erroring
// later. The R1-1 parameter-provenance Describe/probe dispatches are not
// result executions and never increment it.
var pgExecTransportCalls atomic.Int64

// ExecutePGGoverned runs one complete governed attempt and returns the
// internal verified result only when position verification and the lock-set
// audit both pass and cleanup finished. Any failure is classified onto the
// frozen vocabulary: *pgsql.RejectError (rejected), ErrQueryTimeout,
// context.Canceled, ErrQueryResultTooLarge, ErrQueryValidationFailed, or a
// redacted internal failure.
func ExecutePGGoverned(ctx context.Context, in PGExecuteInput) (*PGVerifiedResult, error) {
	res, _, err := ExecutePGGovernedOutcome(ctx, in)
	return res, err
}

// ExecutePGGovernedOutcome is ExecutePGGoverned plus the T10-B evidence
// record: the same shared attempt produces a PGAttemptEvidence on every
// exit path — success, rejection, timeout, cancellation, failure — so later
// claim/finalize orchestration can persist backend identity, remote_state,
// and the classified status without re-running anything. The evidence is
// never nil when input validation passed.
func ExecutePGGovernedOutcome(ctx context.Context, in PGExecuteInput) (*PGVerifiedResult, *PGAttemptEvidence, error) {
	return runPGGovernedAttempt(ctx, in, nil)
}

// runPGGovernedAttempt is the shared attempt body — the T9-B seam. A non-nil
// disclosure stage inserts the provenance-bound policy preflight between the
// rewrite records' pre-wire validation and ExecParams (policy reads spend
// the same attempt budget) and carries the plan out for the caller's
// post-cleanup transform. A nil stage preserves the undisclosed T7 path.
func runPGGovernedAttempt(ctx context.Context, in PGExecuteInput, disc *pgDisclosureStage) (res *PGVerifiedResult, ev *PGAttemptEvidence, err error) {
	if in.ConnConfig == nil || in.Database == "" || in.PinnedSchema == "" || in.Timeout <= 0 {
		return nil, &PGAttemptEvidence{Stage: PGStageInput, Status: pgAttemptStatus(ErrQueryValidationFailed)}, ErrQueryValidationFailed
	}
	a := &pgExecAttempt{ctx: ctx, cfg: in.ConnConfig, database: in.Database, pinned: in.PinnedSchema, poolCache: in.PoolCache, stage: PGStageInput}
	defer func() {
		// A cleanup failure can never hide behind a successful result, and a
		// known primary failure is never masked by it either. Execution locks
		// are released before the bounded remote-state observation runs, so
		// probing can never hold the transaction hostage.
		if cerr := a.close(); cerr != nil && err == nil {
			res, err = nil, cerr
		}
		// One final conclusion per attempt: the evidence always reflects the
		// error actually returned, whatever stage produced it.
		a.evidence.Stage = a.stage
		a.evidence.Status = pgAttemptStatus(err)
		ev = &a.evidence
	}()

	// Unified attempt deadline: an earlier caller deadline still wins through
	// parent propagation.
	attemptCtx, cancel := context.WithTimeout(ctx, in.Timeout)
	defer cancel()
	a.ctx = attemptCtx
	budget, err := pgAttemptBudgetFromContext(attemptCtx)
	if err != nil {
		return nil, nil, err
	}
	a.budget = budget

	// CPU-only stages are bracketed by context checks — no database work
	// continues on a spent or canceled attempt context.
	if err := attemptCtx.Err(); err != nil {
		return nil, nil, a.fail(err)
	}
	// Attempt-owned plan and binding snapshots — before any guard work so a
	// contract fault (untrusted source, plan for different text, malformed
	// mapping) can never reach a connection. The snapshots share no storage
	// with the caller's values.
	plan, err := snapshotPGParameterPlan(in.parameters, in.Statement)
	if err != nil {
		return nil, nil, a.fail(err)
	}
	nav, err := snapshotPGNavigationBinding(in.navigation)
	if err != nil {
		return nil, nil, a.fail(err)
	}
	// The plan source and binding must agree: a navigation plan requires a
	// navigation binding with one locator value per FK column pair, and a
	// binding requires exactly that plan — anything else is an internal
	// wiring defect, never a user error.
	if nav == nil && plan != nil && plan.source == pgParameterSourceNavigation {
		return nil, nil, a.fail(fmt.Errorf("%w: navigation plan without binding", pgsql.ErrEvidenceUnavailable))
	}
	if nav != nil && (plan == nil || plan.source != pgParameterSourceNavigation || len(plan.values) != len(nav.pairs)) {
		return nil, nil, a.fail(fmt.Errorf("%w: navigation binding/plan mismatch", pgsql.ErrEvidenceUnavailable))
	}
	if nav != nil {
		// The statement must be exactly what the trusted builder produces
		// from the owned binding and owned values — a caller or wiring
		// defect that swapped the predicate columns (same target, same
		// parameter count) fails closed before any guard or connection.
		expected, err := newPGNavigationPlan(nav, plan.values)
		if err != nil || expected.statement != in.Statement {
			return nil, nil, a.fail(fmt.Errorf("%w: navigation statement does not match binding", pgsql.ErrEvidenceUnavailable))
		}
	}
	a.parameters = plan
	a.navigation = nav
	if plan != nil {
		a.paramValues = plan.wireValues()
	}

	a.stage = PGStageGuard
	gr, err := pgsql.GuardPG(in.Statement)
	if err != nil {
		return nil, nil, a.fail(err)
	}
	// The parameter contract binds on the guard's immutable tree: a bound
	// plan owes a dense {1..n} reference set, and the ordinary unbound path
	// permits no ParamRef at all — native $k never reaches the wire.
	paramCount := 0
	if a.parameters != nil {
		paramCount = len(a.parameters.values)
	}
	if err := pgsql.ValidateParameterBindings(gr, paramCount); err != nil {
		return nil, nil, a.fail(err)
	}
	if err := attemptCtx.Err(); err != nil {
		return nil, nil, a.fail(err)
	}

	a.stage = PGStageConnect
	if err := a.openExecution(); err != nil {
		return nil, nil, a.fail(err)
	}
	a.stage = PGStageIdentity
	if err := a.readTransactionIdentity(); err != nil {
		return nil, nil, a.fail(err)
	}
	if in.observeLockWait {
		stop := startPGLockSample(attemptCtx, a.cfg, a.backendPID, a.backendStart)
		defer func() { a.evidence.LockWait = stop() }()
	}
	a.stage = PGStageBind
	bind, err := PGBind(attemptCtx, PGBindInput{
		Tx: a.tx, Database: in.Database, PinnedSchema: in.PinnedSchema, Guard: gr,
		requirePinnedSchema: in.requirePinnedSchema,
		navigation:          a.navigation,
	})
	if err != nil {
		return nil, nil, a.fail(err)
	}
	a.bind = bind
	if err := a.collectDerivedIdentities(); err != nil {
		return nil, nil, a.fail(err)
	}
	if pgExecAfterBindHook != nil {
		if err := pgExecAfterBindHook(attemptCtx, a.tx); err != nil {
			return nil, nil, a.fail(err)
		}
	}
	if err := attemptCtx.Err(); err != nil {
		return nil, nil, a.fail(err)
	}
	a.stage = PGStageRewrite
	rw, win, err := pgsql.RewriteFromGuardPaginated(in.Statement, in.PinnedSchema, gr, bind.Resolver, in.Page)
	if err != nil {
		return nil, nil, a.fail(err)
	}
	if err := attemptCtx.Err(); err != nil {
		return nil, nil, a.fail(err)
	}
	if pgExecPostRewriteHook != nil {
		if err := pgExecPostRewriteHook(rw); err != nil {
			return nil, nil, a.fail(err)
		}
	}
	// Expected records are proven against the bound evidence before any user
	// byte reaches the wire — a malformed record set never sends the
	// transport statement.
	if err := verifyPGExpectedLayout(rw, bind); err != nil {
		return nil, nil, a.fail(err)
	}

	// T9-B: the disclosure preflight consumes this attempt's bound and
	// pre-wire-validated records. A policy refusal, evidence fault, or
	// policy-store failure here means the user statement is never sent.
	if disc != nil {
		a.stage = PGStagePreflight
		if err := a.disclosurePreflight(disc, rw, bind); err != nil {
			return nil, nil, a.fail(err)
		}
		if err := attemptCtx.Err(); err != nil {
			return nil, nil, a.fail(err)
		}
	}

	// R1-1: a bound plan's values are proven on their own parameter-only
	// protocol surface before the result statement runs — a conversion
	// failure there has the parameter as its only possible source, so the
	// controlled rejection is attribution, never SQLSTATE coincidence.
	if len(a.paramValues) > 0 {
		a.stage = PGStageParameters
		if err := a.validatePGParameterInputs(rw); err != nil {
			return nil, nil, a.fail(err)
		}
		if err := attemptCtx.Err(); err != nil {
			return nil, nil, a.fail(err)
		}
	}

	a.stage = PGStageExecute
	if err := a.executeAndMaterialize(rw.SQL, win); err != nil {
		return nil, nil, a.fail(err)
	}
	if pgExecAfterMaterializeHook != nil {
		if err := pgExecAfterMaterializeHook(attemptCtx, a.tx); err != nil {
			return nil, nil, a.fail(err)
		}
	}
	a.stage = PGStageVerify
	if err := verifyPGPositions(a.fds, rw, bind); err != nil {
		return nil, nil, a.fail(err)
	}
	if err := attemptCtx.Err(); err != nil {
		return nil, nil, a.fail(err)
	}
	a.stage = PGStageAudit
	if err := a.auditLockSet(); err != nil {
		return nil, nil, a.fail(err)
	}
	if err := attemptCtx.Err(); err != nil {
		return nil, nil, a.fail(err)
	}
	if pgExecAfterAuditHook != nil {
		if err := pgExecAfterAuditHook(attemptCtx, a.tx); err != nil {
			return nil, nil, a.fail(err)
		}
	}

	a.stage = PGStageDeliver
	page, err := win.Result(len(a.rows))
	if err != nil {
		return nil, nil, a.fail(fmt.Errorf("%w: %v", pgsql.ErrEvidenceUnavailable, err))
	}
	out, err := projectPGPublicResult(a.fds, a.rows[:page.RowCount], rw, a.execConn.Conn().TypeMap())
	if err != nil {
		return nil, nil, a.fail(err)
	}
	out.Page = page
	out.FetchCount = win.FetchCount
	out.Refs = rw.Refs
	out.PublicProofs = rw.PublicProofs
	out.Sources = rw.SourceCatalog
	out.BoundRefs = bind.Refs
	// The success verdict must land inside a live attempt: a deadline that
	// passed during the last CPU stages turns this into a timeout, never a
	// delivered result.
	if err := attemptCtx.Err(); err != nil {
		return nil, nil, a.fail(err)
	}
	return out, nil, nil
}
