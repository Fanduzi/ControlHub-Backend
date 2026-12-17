// Package service evaluates and applies result-disclosure policies for query results (fail-closed).
package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// ErrQueryDisclosureBlocked is returned when any column in a query's
// projection lacks an exact disclosure policy. It is the fail-closed default.
var ErrQueryDisclosureBlocked = errors.New("query blocked by result disclosure policy")

// Closed disclosure-block reasons surfaced to operators in details maps.
const (
	DisclosureBlockedReasonMissingPolicy     = "missing_policy"
	DisclosureBlockedReasonClauseRequiresRaw = "clause_requires_raw"
	DisclosureBlockedReasonInvalidPolicy     = "invalid_policy"

	maxDisclosureBlockedColumns = 20
)

// DisclosureBlockedColumn carries strictly server-resolved catalog identifiers
// and a closed reason code explaining why a column was refused by disclosure
// governance. It never carries raw SQL text, literals, or driver errors.
type DisclosureBlockedColumn struct {
	Database string
	Schema   string
	Object   string
	Column   string
	Reason   string
}

// DisclosureBlockedError wraps ErrQueryDisclosureBlocked with deduplicated,
// bounded server-resolved blocked column metadata.
type DisclosureBlockedError struct {
	Columns []DisclosureBlockedColumn
	Total   int
}

func isAllowedDisclosureBlockedReason(reason string) bool {
	switch reason {
	case DisclosureBlockedReasonMissingPolicy,
		DisclosureBlockedReasonClauseRequiresRaw,
		DisclosureBlockedReasonInvalidPolicy:
		return true
	default:
		return false
	}
}

// NewDisclosureBlockedError builds a sanitized, deduplicated, bounded
// DisclosureBlockedError from server-resolved blocked column entries.
// Canonical identifier bytes (including exact case and significant trailing
// spaces preserved by PostgreSQL nopad policy storage) are kept intact.
func NewDisclosureBlockedError(cols []DisclosureBlockedColumn) *DisclosureBlockedError {
	type dedupKey struct {
		database string
		schema   string
		object   string
		column   string
	}
	seen := make(map[dedupKey]struct{}, len(cols))
	out := make([]DisclosureBlockedColumn, 0, min(len(cols), maxDisclosureBlockedColumns))
	total := 0
	for _, c := range cols {
		if strings.TrimSpace(c.Object) == "" || strings.TrimSpace(c.Column) == "" || !isAllowedDisclosureBlockedReason(c.Reason) {
			continue
		}
		clean := DisclosureBlockedColumn{
			Database: c.Database,
			Schema:   c.Schema,
			Object:   c.Object,
			Column:   c.Column,
			Reason:   c.Reason,
		}
		k := dedupKey{
			database: clean.Database,
			schema:   clean.Schema,
			object:   clean.Object,
			column:   clean.Column,
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		total++
		if len(out) < maxDisclosureBlockedColumns {
			out = append(out, clean)
		}
	}
	return &DisclosureBlockedError{
		Columns: out,
		Total:   total,
	}
}

// Sanitized returns a defensive sanitized copy containing only valid catalog
// identifiers and closed reason codes.
func (e *DisclosureBlockedError) Sanitized() *DisclosureBlockedError {
	if e == nil || len(e.Columns) == 0 {
		return nil
	}
	clean := NewDisclosureBlockedError(e.Columns)
	if len(clean.Columns) == 0 {
		return nil
	}
	if e.Total > clean.Total {
		clean.Total = e.Total
	}
	return clean
}

// Unwrap preserves ErrQueryDisclosureBlocked sentinel matching via errors.Is.
func (e *DisclosureBlockedError) Unwrap() error {
	return ErrQueryDisclosureBlocked
}

func formatDisclosureIdent(ident string) string {
	needsQuote := strings.TrimSpace(ident) != ident
	if !needsQuote {
		for i := 0; i < len(ident); i++ {
			b := ident[i]
			if b == '.' || b == '"' || b < 0x20 || b == 0x7f {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return ident
	}
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func (c DisclosureBlockedColumn) detailKey() string {
	obj := formatDisclosureIdent(c.Object)
	col := formatDisclosureIdent(c.Column)
	if c.Schema != "" {
		return formatDisclosureIdent(c.Schema) + "." + obj + "." + col
	}
	return obj + "." + col
}

func (c DisclosureBlockedColumn) canonicalScope() string {
	if c.Database != "" {
		return formatDisclosureIdent(c.Database) + "." + c.detailKey()
	}
	return c.detailKey()
}

// Error formats the canonical blocked column scopes for internal diagnostics.
func (e *DisclosureBlockedError) Error() string {
	if e == nil || len(e.Columns) == 0 {
		return ErrQueryDisclosureBlocked.Error()
	}
	const maxListed = 5
	shown := min(len(e.Columns), maxListed)
	names := make([]string, 0, shown)
	for i := 0; i < shown; i++ {
		names = append(names, e.Columns[i].canonicalScope())
	}
	total := e.Total
	if total < len(e.Columns) {
		total = len(e.Columns)
	}
	if total > shown {
		return fmt.Sprintf("%s: %s (+%d more)", ErrQueryDisclosureBlocked.Error(), strings.Join(names, ", "), total-shown)
	}
	return fmt.Sprintf("%s: %s", ErrQueryDisclosureBlocked.Error(), strings.Join(names, ", "))
}

// SafeMessage returns a concise, zero-data-leak client-facing message naming
// the blocked columns.
func (e *DisclosureBlockedError) SafeMessage() string {
	if e == nil || len(e.Columns) == 0 {
		return ErrQueryDisclosureBlocked.Error()
	}
	const maxListed = 5
	shown := min(len(e.Columns), maxListed)
	names := make([]string, 0, shown)
	for i := 0; i < shown; i++ {
		names = append(names, e.Columns[i].detailKey())
	}
	total := e.Total
	if total < len(e.Columns) {
		total = len(e.Columns)
	}
	if total > shown {
		return fmt.Sprintf("query blocked by result disclosure policy for columns: %s (+%d more)", strings.Join(names, ", "), total-shown)
	}
	if len(names) == 1 {
		return fmt.Sprintf("query blocked by result disclosure policy for column: %s", names[0])
	}
	return fmt.Sprintf("query blocked by result disclosure policy for columns: %s", strings.Join(names, ", "))
}

// Details returns the safe map[columnKey]reason payload for JSON error envelopes.
func (e *DisclosureBlockedError) Details() map[string]string {
	if e == nil || len(e.Columns) == 0 {
		return nil
	}
	out := make(map[string]string, len(e.Columns))
	for _, c := range e.Columns {
		if !isAllowedDisclosureBlockedReason(c.Reason) || c.Object == "" || c.Column == "" {
			continue
		}
		out[c.detailKey()] = c.Reason
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ErrQueryDisclosureBackendFailure is returned when disclosure governance
// machinery itself fails (inspector/read/parse infrastructure), as opposed to a
// policy refusal. The execution service classifies it as a terminal failed
// attempt (Issue #35 AC 4: disclosure policy rejections stay rejected; all
// other post-target disclosure terminal failures record fixed safe failed or
// timeout evidence). The inner cause is %w-wrapped so a canceled or
// deadline-expired disclosure read stays classifiable.
var ErrQueryDisclosureBackendFailure = errors.New("query disclosure governance failed")

// ErrQueryDisclosurePolicyConflict is returned when a policy already exists
// for the requested scope (UNIQUE scope invariant).
var ErrQueryDisclosurePolicyConflict = errors.New("disclosure policy already exists for scope")

// ErrQueryDisclosurePolicyNotFound is returned when an update targets a scope
// with no existing policy.
var ErrQueryDisclosurePolicyNotFound = errors.New("disclosure policy not found")

// QueryDisclosureReader reads disclosure policies. GetByScope is the single
// exact five-part canonical lookup — (target_resource_id, database_name,
// schema_name, object_name, column_name) — that both the legacy MySQL/TiDB
// disclosure path (empty-schema identity) and the later PostgreSQL disclosure
// service consume. There is no fallback: a scope with no row is fail-closed
// "no policy", and lookup never borrows a same-named policy from another
// schema or database.
// DisclosurePolicyScope identifies one exact five-part column scope (under a
// fixed targetResourceID).
type DisclosurePolicyScope struct {
	Database string
	Schema   string
	Object   string
	Column   string
}

// QueryDisclosureBatchReader optionally resolves multiple exact column scopes
// for one target in a single batched query.
type QueryDisclosureBatchReader interface {
	GetByScopes(ctx context.Context, targetResourceID uint64, scopes []DisclosurePolicyScope) (map[DisclosurePolicyScope]model.ResultDisclosurePolicy, error)
}

type QueryDisclosureReader interface {
	ListByTarget(ctx context.Context, targetResourceID uint64) ([]model.ResultDisclosurePolicy, error)
	GetByScope(ctx context.Context, targetResourceID uint64, database, schema, object, column string) (model.ResultDisclosurePolicy, error)
}

// QueryDisclosureWriter writes disclosure policies.
type QueryDisclosureWriter interface {
	Insert(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error)
	Update(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) error
	Delete(ctx context.Context, targetResourceID uint64, database, schema, object, column string) error
}

// QueryDisclosureAuditWriter optionally persists disclosure policy mutations
// and their audit events in a single database transaction.
type QueryDisclosureAuditWriter interface {
	InsertWithAudit(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error)
	UpdateWithAudit(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) error
	DeleteWithAudit(ctx context.Context, actorUserID, targetResourceID uint64, database, schema, object, column string) error
}

// QueryDisclosureBulkWriter optionally executes bulk disclosure policy upserts
// and deletes (for "blocked") in a single transaction with one atomic audit event.
type QueryDisclosureBulkWriter interface {
	BulkUpsertWithAudit(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyBulkRequest) (upserted int, deleted int, err error)
}

// ActiveRevealGrantReader returns active, unexpired, non-revoked temporary
// plaintext reveal grants for one human operator on a target and database.
type ActiveRevealGrantReader interface {
	ListActiveRevealGrants(ctx context.Context, callerUserID, targetResourceID uint64, databaseName string, now time.Time) ([]model.QueryDisclosureRevealGrant, error)
}

type disclosureRevealCallerContextKey struct{}

// withDisclosureRevealCaller attaches a verified human operator user ID to ctx
// so interactive query execution can evaluate that operator's active
// disclosure_reveal grants. Never called for machine credentials or data exports.
func withDisclosureRevealCaller(ctx context.Context, userID uint64) context.Context {
	if userID == 0 {
		return ctx
	}
	return context.WithValue(ctx, disclosureRevealCallerContextKey{}, userID)
}

func disclosureRevealCallerFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil || IsPersonalMachineContext(ctx) {
		return 0, false
	}
	uid, ok := ctx.Value(disclosureRevealCallerContextKey{}).(uint64)
	if !ok || uid == 0 {
		return 0, false
	}
	return uid, true
}

// DisclosurePlan is the resolved disclosure decision for a query's columns.
type DisclosurePlan struct {
	TargetResourceID uint64
	Columns          []ColumnDisclosure
}

// ColumnDisclosure is the per-column disclosure decision.
type ColumnDisclosure struct {
	Provenance           ColumnProvenance
	Mode                 model.ResultDisclosureMode
	CopyAllowed          bool
	RevealGrantID        uint64
	RevealGrantExpiresAt *time.Time
}

func collectPlanRevealGrantIDs(plan DisclosurePlan) []uint64 {
	var ids []uint64
	for _, col := range plan.Columns {
		if col.RevealGrantID == 0 {
			continue
		}
		if !slices.Contains(ids, col.RevealGrantID) {
			ids = append(ids, col.RevealGrantID)
		}
	}
	slices.Sort(ids)
	return ids
}

// QueryDisclosureService evaluates and applies result-disclosure policies.
type QueryDisclosureService struct {
	policies     QueryDisclosureReader
	writer       QueryDisclosureWriter
	inspector    QuerySchemaInspector
	targets      QueryTargetRepository
	schemaCache  *QuerySchemaCache
	revealGrants ActiveRevealGrantReader
	clock        Clock
}

// WithRevealGrants wires the live active disclosure_reveal grant reader used
// during interactive human-operator query execution preflight.
func (s *QueryDisclosureService) WithRevealGrants(reader ActiveRevealGrantReader, clock Clock) *QueryDisclosureService {
	s.revealGrants = reader
	s.clock = clock
	return s
}

func (s *QueryDisclosureService) now() time.Time {
	if s != nil && s.clock != nil {
		return s.clock.Now().UTC()
	}
	return time.Now().UTC()
}

// WithSchemaCache enables bounded TTL caching of target table/column metadata
// during disclosure preflight, keyed by target ID + DSN fingerprint (never
// storing raw DSNs). Callers invalidate on fail-closed column-count drift.
func (s *QueryDisclosureService) WithSchemaCache(cache *QuerySchemaCache) *QueryDisclosureService {
	s.schemaCache = cache
	return s
}

// InvalidateTargetSchemaCache evicts cached schema metadata for targetResourceID.
func (s *QueryDisclosureService) InvalidateTargetSchemaCache(targetResourceID uint64) {
	if s == nil || s.schemaCache == nil {
		return
	}
	s.schemaCache.InvalidateTarget(targetResourceID)
}

// NewQueryDisclosureService constructs a QueryDisclosureService.
func NewQueryDisclosureService(
	policies QueryDisclosureReader,
	writer QueryDisclosureWriter,
	inspector QuerySchemaInspector,
	targets QueryTargetRepository,
) *QueryDisclosureService {
	return &QueryDisclosureService{
		policies:  policies,
		writer:    writer,
		inspector: inspector,
		targets:   targets,
	}
}

// ListPolicies returns all disclosure policies for a target. Validates target
// existence first.
func (s *QueryDisclosureService) ListPolicies(ctx context.Context, targetResourceID uint64) ([]model.ResultDisclosurePolicy, error) {
	if _, err := s.lookupTarget(ctx, targetResourceID); err != nil {
		return nil, err
	}
	return s.policies.ListByTarget(ctx, targetResourceID)
}

// CreatePolicy inserts a new disclosure policy. Validates target existence,
// request fields, and the engine-conditional scope contract first.
func (s *QueryDisclosureService) CreatePolicy(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error) {
	return s.createPolicy(ctx, 0, req)
}

// CreatePolicyWithAudit inserts a new disclosure policy and writes a
// same-transaction audit event attributed to actorUserID when supported.
func (s *QueryDisclosureService) CreatePolicyWithAudit(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error) {
	return s.createPolicy(ctx, actorUserID, req)
}

func (s *QueryDisclosureService) createPolicy(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error) {
	if err := req.Validate(); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	target, err := s.lookupTarget(ctx, req.TargetResourceID)
	if err != nil {
		return 0, err
	}
	if err := validatePolicyScope(target, req.SchemaName, req.DatabaseName, req.ObjectName, req.ColumnName); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	if actorUserID != 0 {
		if audited, ok := s.writer.(QueryDisclosureAuditWriter); ok {
			return audited.InsertWithAudit(ctx, actorUserID, req)
		}
	}
	return s.writer.Insert(ctx, req)
}

// UpdatePolicy modifies an existing disclosure policy. Validates target
// existence, request fields, and the engine-conditional scope contract first.
func (s *QueryDisclosureService) UpdatePolicy(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) error {
	return s.updatePolicy(ctx, 0, req)
}

// UpdatePolicyWithAudit modifies a disclosure policy and writes a
// same-transaction audit event attributed to actorUserID when supported.
func (s *QueryDisclosureService) UpdatePolicyWithAudit(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) error {
	return s.updatePolicy(ctx, actorUserID, req)
}

func (s *QueryDisclosureService) updatePolicy(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) error {
	if err := req.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	target, err := s.lookupTarget(ctx, req.TargetResourceID)
	if err != nil {
		return err
	}
	if err := validatePolicyScope(target, req.SchemaName, req.DatabaseName, req.ObjectName, req.ColumnName); err != nil {
		return fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	var errWrite error
	if actorUserID != 0 {
		if audited, ok := s.writer.(QueryDisclosureAuditWriter); ok {
			errWrite = audited.UpdateWithAudit(ctx, actorUserID, req)
		} else {
			errWrite = s.writer.Update(ctx, req)
		}
	} else {
		errWrite = s.writer.Update(ctx, req)
	}
	if errWrite != nil {
		if errors.Is(errWrite, sql.ErrNoRows) {
			return ErrQueryDisclosurePolicyNotFound
		}
		return errWrite
	}
	return nil
}

// DeletePolicy removes a disclosure policy by its exact five-part scope. It is
// idempotent. The engine-conditional schema contract is the same as writes:
// PostgreSQL scopes require an explicit schema, other engines keep the
// empty-schema identity.
func (s *QueryDisclosureService) DeletePolicy(ctx context.Context, targetResourceID uint64, database, schema, object, column string) error {
	return s.deletePolicy(ctx, 0, targetResourceID, database, schema, object, column)
}

// DeletePolicyWithAudit removes a disclosure policy and writes a
// same-transaction audit event attributed to actorUserID when supported.
func (s *QueryDisclosureService) DeletePolicyWithAudit(ctx context.Context, actorUserID, targetResourceID uint64, database, schema, object, column string) error {
	return s.deletePolicy(ctx, actorUserID, targetResourceID, database, schema, object, column)
}

func (s *QueryDisclosureService) deletePolicy(ctx context.Context, actorUserID, targetResourceID uint64, database, schema, object, column string) error {
	target, err := s.lookupTarget(ctx, targetResourceID)
	if err != nil {
		return err
	}
	if err := validatePolicyScope(target, schema, database, object, column); err != nil {
		return fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	if actorUserID != 0 {
		if audited, ok := s.writer.(QueryDisclosureAuditWriter); ok {
			return audited.DeleteWithAudit(ctx, actorUserID, targetResourceID, database, schema, object, column)
		}
	}
	return s.writer.Delete(ctx, targetResourceID, database, schema, object, column)
}

// BulkUpsertPoliciesWithAudit validates and applies a bounded batch of
// disclosure policy upserts and deletes ("blocked") in a single transaction
// with one atomic query.disclosure_policy.bulk_updated audit event.
func (s *QueryDisclosureService) BulkUpsertPoliciesWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.ResultDisclosurePolicyBulkRequest,
) (model.ResultDisclosurePolicyBulkResponse, error) {
	if err := req.Validate(); err != nil {
		return model.ResultDisclosurePolicyBulkResponse{}, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	target, err := s.lookupTarget(ctx, req.TargetResourceID)
	if err != nil {
		return model.ResultDisclosurePolicyBulkResponse{}, err
	}
	type normPair struct {
		object string
		column string
	}
	isPG := target.ConnectionContext.Engine == "postgresql"
	seen := make(map[normPair]struct{}, len(req.Items))
	for i, item := range req.Items {
		if err := validatePolicyScope(target, req.SchemaName, req.DatabaseName, item.ObjectName, item.ColumnName); err != nil {
			return model.ResultDisclosurePolicyBulkResponse{}, fmt.Errorf("%w: items[%d]: %v", ErrQueryValidationFailed, i, err)
		}
		p := normPair{object: item.ObjectName, column: item.ColumnName}
		if !isPG {
			p.object = strings.ToLower(p.object)
			p.column = strings.ToLower(p.column)
		}
		if _, dup := seen[p]; dup {
			return model.ResultDisclosurePolicyBulkResponse{}, fmt.Errorf("%w: items[%d]: duplicate policy scope %s.%s", ErrQueryValidationFailed, i, item.ObjectName, item.ColumnName)
		}
		seen[p] = struct{}{}
	}
	bulkWriter, ok := s.writer.(QueryDisclosureBulkWriter)
	if !ok {
		return model.ResultDisclosurePolicyBulkResponse{}, fmt.Errorf("bulk disclosure policy writer unavailable")
	}
	upserted, deleted, err := bulkWriter.BulkUpsertWithAudit(ctx, actorUserID, req)
	if err != nil {
		return model.ResultDisclosurePolicyBulkResponse{}, err
	}
	return model.ResultDisclosurePolicyBulkResponse{
		TargetResourceID: req.TargetResourceID,
		DatabaseName:     req.DatabaseName,
		SchemaName:       req.SchemaName,
		Upserted:         upserted,
		Deleted:          deleted,
		Total:            len(req.Items),
	}, nil
}

// Preflight resolves column provenance from a guarded SQL statement and checks
// disclosure policies. Returns a DisclosurePlan with per-column modes, or
// ErrQueryDisclosureBlocked if any column lacks an exact policy. Called after
// QueryGuard.Guard, before executor.
func (s *QueryDisclosureService) Preflight(
	ctx context.Context,
	dsn string,
	targetResourceID uint64,
	guarded GuardedQuery,
) (DisclosurePlan, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return DisclosurePlan{}, fmt.Errorf("%w: %w", ErrQueryDisclosureBackendFailure, err)
	}

	inspector := s.inspectorForPreflight(targetResourceID)
	projection, err := resolveExecuteProjection(ctx, inspector, executeProjectionInput{
		dsn:      dsn,
		database: cfg.DBName,
		guarded:  guarded,
	})
	if err != nil {
		// Unknown columns are client SQL validation errors (400), not
		// disclosure policy denials (403).
		var uerr *UnknownColumnError
		if errors.As(err, &uerr) {
			return DisclosurePlan{}, fmt.Errorf("%w: unknown column %q on table %q", ErrQueryValidationFailed, uerr.Column, uerr.Table)
		}
		// Unsupported/unresolvable projection shape is a governance refusal
		// (blocked). Anything else in the projection read is disclosure
		// machinery failure (infra/read), not a policy rejection: the cause is
		// %w-wrapped so the execution service can classify cancellation and
		// deadline via errors.Is (Issue #35).
		if errors.Is(err, errProjectionUnsupported) {
			return DisclosurePlan{}, fmt.Errorf("%w: %v", ErrQueryDisclosureBlocked, err)
		}
		return DisclosurePlan{}, fmt.Errorf("%w: %w", ErrQueryDisclosureBackendFailure, err)
	}

	if len(projection.Columns) == 0 {
		return DisclosurePlan{}, fmt.Errorf("%w: statement produces no resolvable columns for disclosure governance", ErrQueryDisclosureBlocked)
	}

	return s.buildDisclosurePlan(ctx, targetResourceID, projection)
}

// PreflightRelatedRecords resolves column provenance from FK metadata (no SQL
// parsing) and checks disclosure policies. Called with the referenced table's
// database and name before executor.
func (s *QueryDisclosureService) PreflightRelatedRecords(
	ctx context.Context,
	dsn string,
	targetResourceID uint64,
	referencedDatabase string,
	referencedTable string,
) (DisclosurePlan, error) {
	inspector := s.inspectorForPreflight(targetResourceID)
	detail, err := inspector.GetObjectDetails(ctx, dsn, referencedDatabase, referencedTable, "table")
	if err != nil {
		// Inspector/read infrastructure failure is disclosure machinery
		// failure, not a policy refusal: wrap it in the backend sentinel so the
		// navigation service classifies it as fixed failed evidence exactly
		// like core execution (Issue #35 AC 4 / Issue #36).
		return DisclosurePlan{}, fmt.Errorf("%w: %w", ErrQueryDisclosureBackendFailure, err)
	}
	if detail == nil {
		return DisclosurePlan{}, fmt.Errorf("%w: related-record metadata is missing", ErrQueryDisclosureBlocked)
	}

	projection := ProjectionPlan{Columns: make([]ColumnProvenance, 0, len(detail.Columns))}
	for _, col := range detail.Columns {
		projection.Columns = append(projection.Columns, ColumnProvenance{
			OutputName:           col.Name,
			SourceDatabase:       referencedDatabase,
			SourceObject:         referencedTable,
			SourceColumn:         col.Name,
			ExpandedFromWildcard: true,
		})
	}

	return s.buildDisclosurePlan(ctx, targetResourceID, projection)
}

func validateWildcardColumnName(idx int, cd ColumnDisclosure, actualName string) error {
	if !cd.Provenance.ExpandedFromWildcard {
		return nil
	}
	expectedName := cd.Provenance.OutputName
	if expectedName == "" {
		expectedName = cd.Provenance.SourceColumn
	}
	if expectedName == "" || actualName != expectedName {
		return fmt.Errorf("%w: wildcard column %d name mismatch (expected %q, got %q)", ErrQueryDisclosureBlocked, idx, expectedName, actualName)
	}
	return nil
}

// Apply transforms result rows according to the disclosure plan. For
// masked_no_copy columns, non-null values are replaced with "[MASKED]". For
// raw_copy_allowed columns, values pass through unchanged. Returns transformed
// rows and updated column metadata with DisplayMode/CopyAllowed.
//
// Returns an error if the plan column count doesn't match the result column
// count, or if any wildcard-expanded column's expected name/order disagrees
// with the actual column returned by the executor — catching schema drift
// (including same-width column reordering or replacement while metadata is
// cached) that could otherwise leak unplanned raw values or mis-apply a reveal
// grant. Any detected drift invalidates the target's cached schema metadata.
//
// Defensive validation: each ColumnDisclosure is validated before copying rows.
// Invalid mode/copy pairs, blocked mode, empty mode, or unknown values cause
// rejection before any row values can be returned.
func (s *QueryDisclosureService) Apply(
	plan DisclosurePlan,
	columns []model.QueryResultColumn,
	rows [][]any,
) ([]model.QueryResultColumn, [][]any, error) {
	if len(plan.Columns) == 0 {
		return nil, nil, fmt.Errorf("%w: disclosure plan has no columns; cannot validate result safety", ErrQueryDisclosureBlocked)
	}

	if len(plan.Columns) != len(columns) {
		s.InvalidateTargetSchemaCache(plan.TargetResourceID)
		return nil, nil, fmt.Errorf("%w: plan has %d columns but result has %d", ErrQueryDisclosureBlocked, len(plan.Columns), len(columns))
	}

	// Defensive validation: verify wildcard column alignment and each column
	// disclosure decision before copying any row values.
	for i, cd := range plan.Columns {
		if err := validateWildcardColumnName(i, cd, columns[i].Name); err != nil {
			s.InvalidateTargetSchemaCache(plan.TargetResourceID)
			return nil, nil, err
		}
		if err := cd.Mode.Validate(); err != nil {
			return nil, nil, fmt.Errorf("%w: column %d has invalid mode: %v", ErrQueryDisclosureBlocked, i, err)
		}
		if cd.Mode == model.ResultDisclosureRawCopyAllowed && !cd.CopyAllowed {
			return nil, nil, fmt.Errorf("%w: column %d has raw mode but copyAllowed=false", ErrQueryDisclosureBlocked, i)
		}
		if cd.Mode == model.ResultDisclosureMaskedNoCopy && cd.CopyAllowed {
			return nil, nil, fmt.Errorf("%w: column %d has masked mode but copyAllowed=true", ErrQueryDisclosureBlocked, i)
		}
	}

	// Update column metadata with disclosure decisions and provenance.
	outColumns := make([]model.QueryResultColumn, len(columns))
	copy(outColumns, columns)
	for i, cd := range plan.Columns {
		outColumns[i].DisplayMode = cd.Mode
		outColumns[i].CopyAllowed = cd.CopyAllowed
		if cd.Provenance.SourceObject != "" && cd.Provenance.SourceColumn != "" {
			outColumns[i].SourceDatabase = cd.Provenance.SourceDatabase
			outColumns[i].SourceSchema = cd.Provenance.SourceSchema
			outColumns[i].SourceTable = cd.Provenance.SourceObject
			outColumns[i].SourceColumn = cd.Provenance.SourceColumn
		}
		if cd.RevealGrantID != 0 {
			outColumns[i].RevealGrantID = cd.RevealGrantID
			if cd.RevealGrantExpiresAt != nil {
				exp := cd.RevealGrantExpiresAt.UTC()
				outColumns[i].RevealGrantExpiresAt = &exp
			}
		}
	}

	// Transform row values for masked columns.
	outRows := make([][]any, len(rows))
	for r, row := range rows {
		if len(row) != len(columns) {
			return nil, nil, fmt.Errorf("%w: row %d has %d cells but expected %d", ErrQueryDisclosureBlocked, r, len(row), len(columns))
		}
		outRow := make([]any, len(row))
		copy(outRow, row)
		for c, cd := range plan.Columns {
			outRow[c] = applyDisclosureMask(outRow[c], cd.Mode)
		}
		outRows[r] = outRow
	}

	return outColumns, outRows, nil
}

// buildDisclosurePlan looks up policies for each projected column and assembles
// the DisclosurePlan. Returns ErrQueryDisclosureBlocked if any column lacks an
// exact policy. Literal-only columns (empty source fields) are automatically
// marked raw_copy_allowed without a policy lookup.
func (s *QueryDisclosureService) buildDisclosurePlan(ctx context.Context, targetResourceID uint64, projection ProjectionPlan) (DisclosurePlan, error) {
	plan := DisclosurePlan{
		TargetResourceID: targetResourceID,
		Columns:          make([]ColumnDisclosure, 0, len(projection.Columns)),
	}

	var batchPolicies map[DisclosurePolicyScope]model.ResultDisclosurePolicy
	haveBatch := false
	if batchReader, ok := s.policies.(QueryDisclosureBatchReader); ok {
		seenScopes := make(map[DisclosurePolicyScope]struct{}, len(projection.Columns)+len(projection.ClauseColumns))
		scopes := make([]DisclosurePolicyScope, 0, len(projection.Columns)+len(projection.ClauseColumns))
		addScope := func(col ColumnProvenance) {
			if col.SourceDatabase == "" && col.SourceObject == "" && col.SourceColumn == "" {
				return
			}
			sc := DisclosurePolicyScope{
				Database: col.SourceDatabase,
				Schema:   col.SourceSchema,
				Object:   col.SourceObject,
				Column:   col.SourceColumn,
			}
			if _, dup := seenScopes[sc]; !dup {
				seenScopes[sc] = struct{}{}
				scopes = append(scopes, sc)
			}
		}
		for _, col := range projection.Columns {
			addScope(col)
		}
		for _, col := range projection.ClauseColumns {
			addScope(col)
		}
		if len(scopes) > 0 {
			loaded, err := batchReader.GetByScopes(ctx, targetResourceID, scopes)
			if err != nil {
				return DisclosurePlan{}, fmt.Errorf("%w: %w", ErrQueryDisclosureBackendFailure, err)
			}
			batchPolicies = loaded
			haveBatch = true
		}
	}

	type policyLookupOutcome struct {
		mode          model.ResultDisclosureMode
		blockedReason string
	}
	resolved := make(map[DisclosurePolicyScope]policyLookupOutcome, len(projection.Columns)+len(projection.ClauseColumns))

	lookupOutcome := func(col ColumnProvenance) (policyLookupOutcome, error) {
		key := DisclosurePolicyScope{
			Database: col.SourceDatabase,
			Schema:   col.SourceSchema,
			Object:   col.SourceObject,
			Column:   col.SourceColumn,
		}
		if out, ok := resolved[key]; ok {
			return out, nil
		}
		var (
			policy model.ResultDisclosurePolicy
			err    error
		)
		if haveBatch {
			var found bool
			policy, found = batchPolicies[key]
			if !found {
				err = sql.ErrNoRows
			}
		} else {
			policy, err = s.policies.GetByScope(ctx, targetResourceID, col.SourceDatabase, col.SourceSchema, col.SourceObject, col.SourceColumn)
		}
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				out := policyLookupOutcome{blockedReason: DisclosureBlockedReasonMissingPolicy}
				resolved[key] = out
				return out, nil
			}
			// Policy-read infrastructure failure: not a policy refusal, so the
			// execution service records it as a terminal failed attempt instead of
			// a rejected one (Issue #35 AC 4).
			return policyLookupOutcome{}, fmt.Errorf("%w: %w", ErrQueryDisclosureBackendFailure, err)
		}
		if err := policy.Mode.Validate(); err != nil {
			out := policyLookupOutcome{blockedReason: DisclosureBlockedReasonInvalidPolicy}
			resolved[key] = out
			return out, nil
		}
		out := policyLookupOutcome{mode: policy.Mode}
		resolved[key] = out
		return out, nil
	}

	var blockedCols []DisclosureBlockedColumn
	recordBlocked := func(col ColumnProvenance, reason string) {
		blockedCols = append(blockedCols, DisclosureBlockedColumn{
			Database: col.SourceDatabase,
			Schema:   col.SourceSchema,
			Object:   col.SourceObject,
			Column:   col.SourceColumn,
			Reason:   reason,
		})
	}

	for _, col := range projection.Columns {
		if col.SourceDatabase == "" && col.SourceObject == "" && col.SourceColumn == "" {
			// Literal-only column: no table data to govern.
			plan.Columns = append(plan.Columns, ColumnDisclosure{
				Provenance:  col,
				Mode:        model.ResultDisclosureRawCopyAllowed,
				CopyAllowed: true,
			})
			continue
		}
		out, err := lookupOutcome(col)
		if err != nil {
			return DisclosurePlan{}, err
		}
		if out.blockedReason != "" {
			recordBlocked(col, out.blockedReason)
			continue
		}
		plan.Columns = append(plan.Columns, ColumnDisclosure{
			Provenance:  col,
			Mode:        out.mode,
			CopyAllowed: out.mode == model.ResultDisclosureRawCopyAllowed,
		})
	}
	for _, col := range projection.ClauseColumns {
		out, err := lookupOutcome(col)
		if err != nil {
			return DisclosurePlan{}, err
		}
		if out.blockedReason != "" {
			recordBlocked(col, out.blockedReason)
			continue
		}
		if out.mode != model.ResultDisclosureRawCopyAllowed {
			recordBlocked(col, DisclosureBlockedReasonClauseRequiresRaw)
		}
	}
	if len(blockedCols) > 0 {
		return DisclosurePlan{}, NewDisclosureBlockedError(blockedCols)
	}
	if err := s.applyActiveRevealGrants(ctx, targetResourceID, &plan); err != nil {
		return DisclosurePlan{}, err
	}
	return plan, nil
}

// applyActiveRevealGrants elevates masked_no_copy projected columns to
// raw_copy_allowed ONLY for the exact human operator holding an active,
// unexpired, non-revoked disclosure_reveal grant matching the exact canonical
// five-part column scope. Absent/blocked columns are already rejected before
// this runs; machine callers and data exports never attach a reveal caller.
func (s *QueryDisclosureService) applyActiveRevealGrants(ctx context.Context, targetResourceID uint64, plan *DisclosurePlan) error {
	if s == nil || s.revealGrants == nil || plan == nil || targetResourceID == 0 {
		return nil
	}
	callerUserID, ok := disclosureRevealCallerFromContext(ctx)
	if !ok {
		return nil
	}
	databases := make([]string, 0, 1)
	seenDB := make(map[string]struct{}, 1)
	for _, col := range plan.Columns {
		if col.Mode != model.ResultDisclosureMaskedNoCopy {
			continue
		}
		if col.Provenance.SourceDatabase == "" || col.Provenance.SourceObject == "" || col.Provenance.SourceColumn == "" {
			continue
		}
		if _, dup := seenDB[col.Provenance.SourceDatabase]; !dup {
			seenDB[col.Provenance.SourceDatabase] = struct{}{}
			databases = append(databases, col.Provenance.SourceDatabase)
		}
	}
	if len(databases) == 0 {
		return nil
	}

	now := s.now()
	activeByScope := make(map[DisclosurePolicyScope]model.QueryDisclosureRevealGrant)
	for _, dbName := range databases {
		grants, err := s.revealGrants.ListActiveRevealGrants(ctx, callerUserID, targetResourceID, dbName, now)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrQueryDisclosureBackendFailure, err)
		}
		for _, g := range grants {
			if g.RequestID == 0 || g.RequesterUserID != callerUserID || g.TargetResourceID != targetResourceID || g.DatabaseName != dbName {
				continue
			}
			exp := g.ExpiresAt.UTC()
			if !exp.After(now) {
				continue
			}
			g.ExpiresAt = exp
			key := DisclosurePolicyScope{
				Database: g.DatabaseName,
				Schema:   g.SchemaName,
				Object:   g.ObjectName,
				Column:   g.ColumnName,
			}
			cur, exists := activeByScope[key]
			if !exists || g.ExpiresAt.After(cur.ExpiresAt) || (g.ExpiresAt.Equal(cur.ExpiresAt) && g.RequestID > cur.RequestID) {
				activeByScope[key] = g
			}
		}
	}
	if len(activeByScope) == 0 {
		return nil
	}

	for i := range plan.Columns {
		if plan.Columns[i].Mode != model.ResultDisclosureMaskedNoCopy {
			continue
		}
		prov := plan.Columns[i].Provenance
		key := DisclosurePolicyScope{
			Database: prov.SourceDatabase,
			Schema:   prov.SourceSchema,
			Object:   prov.SourceObject,
			Column:   prov.SourceColumn,
		}
		grant, matched := activeByScope[key]
		if !matched {
			continue
		}
		exp := grant.ExpiresAt.UTC()
		plan.Columns[i].Mode = model.ResultDisclosureRawCopyAllowed
		plan.Columns[i].CopyAllowed = true
		plan.Columns[i].RevealGrantID = grant.RequestID
		plan.Columns[i].RevealGrantExpiresAt = &exp
	}
	return nil
}

// validatePolicyScope is the canonical scope-validation path shared by create,
// update, and delete (T9-A-R1). It first applies the engine-agnostic name
// shape every management operation must enforce — requiredness, bounded
// length, no NUL bytes — via the same model helper upsert requests use, so a
// scope reaching the writer can never skip checks just because it carries no
// mode. It then applies the engine-conditional contract for the canonical
// five-part key (G1/G10): a PostgreSQL policy identity must carry an explicit
// schema — missing schema is a controlled validation error, never silently
// resolved to public or the connection default_schema — while every other
// engine keeps the legacy empty schema and the strict ASCII identifier rule
// MySQL/TiDB policies have always used.
func validatePolicyScope(target model.QueryTarget, schema, database, object, column string) error {
	for _, f := range []struct {
		name, value string
		required    bool
	}{
		{"database_name", database, true},
		{"schema_name", schema, false},
		{"object_name", object, true},
		{"column_name", column, true},
	} {
		if err := model.ValidateIdentifierShape(f.name, f.value, f.required); err != nil {
			return err
		}
	}
	if target.ConnectionContext.Engine == "postgresql" {
		if schema == "" {
			return fmt.Errorf("schema_name is required for postgresql policy scopes")
		}
		return nil
	}
	if schema != "" {
		return fmt.Errorf("schema_name must be empty for %q policy scopes", target.ConnectionContext.Engine)
	}
	for _, f := range []struct{ name, value string }{
		{"database_name", database},
		{"object_name", object},
		{"column_name", column},
	} {
		if err := model.ValidateLegacyScopeIdentifier(f.name, f.value); err != nil {
			return err
		}
	}
	return nil
}

func (s *QueryDisclosureService) inspectorForPreflight(targetResourceID uint64) QuerySchemaInspector {
	if s.schemaCache == nil || s.inspector == nil || targetResourceID == 0 {
		return s.inspector
	}
	return &cachedDisclosureInspector{
		inner:    s.inspector,
		cache:    s.schemaCache,
		targetID: targetResourceID,
	}
}

type cachedDisclosureInspector struct {
	inner    QuerySchemaInspector
	cache    *QuerySchemaCache
	targetID uint64
}

func (c *cachedDisclosureInspector) ListDatabases(ctx context.Context, dsn, q string, includeSystem bool, page, pageSize int) ([]DatabaseSummary, model.PageInfo, error) {
	return c.inner.ListDatabases(ctx, dsn, q, includeSystem, page, pageSize)
}

func (c *cachedDisclosureInspector) ListObjects(ctx context.Context, dsn, database, kind, q string, page, pageSize int) ([]ObjectSummary, model.PageInfo, error) {
	return c.inner.ListObjects(ctx, dsn, database, kind, q, page, pageSize)
}

func (c *cachedDisclosureInspector) GetTableDefinition(ctx context.Context, dsn, database, name string) (*TableDefinition, error) {
	return c.inner.GetTableDefinition(ctx, dsn, database, name)
}

func (c *cachedDisclosureInspector) GetRelationshipMap(ctx context.Context, dsn, database, name string) (*RelationshipMapResult, error) {
	return c.inner.GetRelationshipMap(ctx, dsn, database, name)
}

func (c *cachedDisclosureInspector) GetObjectDetails(ctx context.Context, dsn, database, name, kind string) (*ObjectDetail, error) {
	sum := sha256.Sum256([]byte(dsn))
	key := cacheKey("disclosure-object", c.targetID, hex.EncodeToString(sum[:16]), database, "", kind, name, 0, 0, false)
	if cached, ok := c.cache.Get(key); ok {
		if detail, valid := cached.(*ObjectDetail); valid {
			return detail, nil
		}
	}
	val, err, _ := c.cache.DoContext(ctx, key, func(sfCtx context.Context) (any, error) {
		detail, err := c.inner.GetObjectDetails(sfCtx, dsn, database, name, kind)
		if err != nil {
			return nil, err
		}
		if detail != nil {
			c.cache.Set(key, detail)
		}
		return detail, nil
	})
	if err != nil {
		return nil, err
	}
	detail, _ := val.(*ObjectDetail)
	return detail, nil
}

// lookupTarget returns the target resource from the query target read model.
func (s *QueryDisclosureService) lookupTarget(ctx context.Context, targetResourceID uint64) (model.QueryTarget, error) {
	targets, _, err := s.targets.ListQueryTargets(ctx, model.QueryTargetListQuery{TargetID: targetResourceID})
	if err != nil {
		return model.QueryTarget{}, ErrQueryTargetNotFound
	}
	for _, t := range targets {
		if t.ResourceID == targetResourceID {
			return t, nil
		}
	}
	return model.QueryTarget{}, ErrQueryTargetNotFound
}
