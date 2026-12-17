package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// NavigateRelatedRecords executes a governed FK navigation: it resolves the
// target, retrieves FK metadata from the schema inspector, matches the
// constraint, validates referenced identifiers, constructs a parameterized
// SELECT with a server-clamped numeric LIMIT, binds values, and records history
// + audit. The browser never supplies referenced identifiers, SQL, credentials,
// or actor identity. Every attempt is recorded; localValues, result rows, SQL
// text, DSN, and credentials are never persisted.
func (s *QueryExecutionService) NavigateRelatedRecords(ctx context.Context, actorUserID uint64, targetID uint64, req model.RelatedRecordNavigationRequest) (model.RelatedRecordNavigationResponse, error) {
	identity := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: actorUserID}
	if actorUserID == 0 || targetID == 0 || identity.Validate() != nil {
		return model.RelatedRecordNavigationResponse{}, fmt.Errorf("%w: invalid execution identity", ErrQueryValidationFailed)
	}
	if err := req.Validate(); err != nil {
		return model.RelatedRecordNavigationResponse{}, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	// Engine dispatch: only when the construction-time PG HTTP capability is
	// wired may a postgresql target leave the legacy path — source.schema is
	// the PG source-identity segment there, not a rejected field. The
	// minimal metadata read never resolves credentials or occupies a key.
	if s.pgHTTPEntries {
		target, terr := s.pgDispatchTarget(ctx, targetID)
		if terr != nil {
			return model.RelatedRecordNavigationResponse{}, terr
		}
		if err := requireMFAForProductionTarget(ctx, target); err != nil {
			return model.RelatedRecordNavigationResponse{}, err
		}
		if isPGEngine(target.ConnectionContext.Engine) {
			return s.navigatePGHTTP(ctx, identity, target, req)
		}
	}
	// The pinned-schema selector stays fail-closed for the MySQL/TiDB
	// navigation path; source.database keeps its browse-scope meaning.
	if req.Source.Schema != "" {
		return model.RelatedRecordNavigationResponse{}, fmt.Errorf("%w: source.schema is not supported", ErrQueryValidationFailed)
	}

	// The request belongs to this attempt: clone the locator values and the
	// capability list before any external call so caller mutation can never
	// reach the claim digest, the bound SQL values, or the delivery gate.
	localValues := append([]string(nil), req.LocalValues...)
	req.Capabilities = append([]string(nil), req.Capabilities...)
	start := s.clock.Now()

	// 1. Resolve governed target access (same path as Execute).
	access, err := s.access.Resolve(ctx, actorUserID, targetID)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return model.RelatedRecordNavigationResponse{}, err
		}
		var accessErr *TargetAccessError
		if errors.As(err, &accessErr) {
			// access.Target is populated even on denial so we can record the
			// rejected attempt. Before FK resolution, the attempt carries no
			// relation identity — fixed generic metadata only.
			denied := newMySQLExecutionAttempt(s, access.Target, identity, mysqlEntryNavigation, start)
			return denied.navReject(ctx, "navigation_not_allowed", accessErr.Error(),
				fmt.Errorf("%w: %s", ErrQueryNotAllowed, accessErr.Error()))
		}
		return model.RelatedRecordNavigationResponse{}, err
	}

	target := access.Target
	if err := requireMFAForProductionTarget(ctx, target); err != nil {
		return model.RelatedRecordNavigationResponse{}, err
	}
	attempt := newMySQLExecutionAttempt(s, target, identity, mysqlEntryNavigation, start)

	// 2. Retrieve source table FK metadata via the schema inspector exactly
	// once. The raw inspector error must never be exposed, persisted, or
	// audited.
	detail, err := s.inspector.GetObjectDetails(ctx, access.dsn, req.Source.Database, req.Source.Object, req.Source.Kind)
	if err != nil {
		// A canceled or deadline-expired inspector read is NOT a governance
		// rejection — it is a terminal failed/timeout client-cancellation or
		// deadline outcome and must reach the shared atomic evidence path
		// (Issue #35 / #36), exactly as disclosure preflight and query
		// execution do. Every other inspector failure stays a rejected
		// navigation_source_error attempt with the public
		// ErrNavigationSourceNotFound contract unchanged (Issue #40).
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Pre-claim preparation failure: the returned error is the bare
			// canonical sentinel — no wrapped safe message on the chain.
			return attempt.navPreparationOutcome(ctx, err)
		}
		return attempt.navReject(ctx, "navigation_source_error", "could not retrieve source table metadata",
			ErrNavigationSourceNotFound)
	}
	if detail == nil {
		// A nil detail with a nil error is a provider contract violation —
		// fail closed with the controlled source error and never fabricate
		// relation metadata or dereference the nil snapshot.
		return attempt.navReject(ctx, "navigation_source_error", "could not retrieve source table metadata",
			ErrNavigationSourceNotFound)
	}

	// 3. Match the FK constraint by name, then take an owned copy of the
	// summary and its ordered column list — the provider's slices must never
	// alias the digest, the bound values, or the recorded relation identity.
	var matchedFK *FKSummary
	for i := range detail.ForeignKeys {
		if detail.ForeignKeys[i].Name == req.Source.ForeignKey {
			fk := detail.ForeignKeys[i]
			fk.Columns = append([]FKColumn(nil), fk.Columns...)
			matchedFK = &fk
			break
		}
	}
	if matchedFK == nil {
		return attempt.navReject(ctx, "navigation_fk_not_found", "foreign key not found on source table",
			ErrNavigationSourceNotFound)
	}

	// 4. Validate the live FK metadata is structurally sound and consistent.
	if err := validateRelatedRecordsFKMetadata(matchedFK); err != nil {
		return attempt.navReject(ctx, "navigation_metadata_invalid", "foreign key metadata is invalid",
			ErrNavigationSourceNotFound)
	}
	attempt.setNavigationRelation(matchedFK)

	// 5. Validate localValues count matches FK column count.
	if len(localValues) != len(matchedFK.Columns) {
		return attempt.navReject(ctx, "navigation_value_mismatch", "localValues count does not match foreign key column count",
			ErrNavigationValueMismatch)
	}

	limit := req.ClampMaxRows()
	if target.IsProductionEnvironment() && limit > productionHardMaxRows {
		limit = productionHardMaxRows
	}

	// Claim admission runs after trusted preparation and the resolved limit
	// but before disclosure preflight and result execution: a non-empty key
	// occupies the (target, key) slot once with empty connection scope.
	timeout := defaultQueryTimeout
	if target.IsProductionEnvironment() {
		timeout = productionQueryTimeout
	}
	digest := s.mysqlNavigationDigest(req.Source.Database, req.Source.Object, matchedFK, localValues, limit)
	if err := attempt.admit(ctx, req.ClientExecutionID, digest, timeout); err != nil {
		return model.RelatedRecordNavigationResponse{}, err
	}

	// 6. Disclosure preflight for related records.
	refSchema := matchedFK.Columns[0].ReferencedSchema
	refTable := matchedFK.Columns[0].ReferencedTable

	preflightCtx := ctx
	if identity.Kind == model.QueryExecutionActorUser && identity.PersonalOwnerID == 0 && !IsPersonalMachineContext(ctx) {
		preflightCtx = withDisclosureRevealCaller(ctx, identity.ID)
	}
	plan, err := s.disclosure.PreflightRelatedRecords(preflightCtx, access.dsn, target.ResourceID, refSchema, refTable)
	if err != nil {
		// A genuine public disclosure-policy rejection stays rejected. A
		// canceled or deadline-expired disclosure read is NOT a policy
		// rejection — it is a terminal failed/timeout client-cancellation or
		// deadline outcome and must reach the shared atomic evidence path
		// (Issue #35), exactly as core query execution does.
		if errors.Is(err, ErrQueryDisclosureBlocked) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			var blocked *DisclosureBlockedError
			if errors.As(err, &blocked) {
				if safe := blocked.Sanitized(); safe != nil && len(safe.Columns) > 0 {
					return attempt.navReject(ctx, "query_result_disclosure_blocked", safe.SafeMessage(),
						fmt.Errorf("%w: %w", ErrQueryNotAllowed, safe))
				}
			}
			return attempt.navReject(ctx, "query_result_disclosure_blocked", "query blocked by result disclosure policy",
				fmt.Errorf("%w: %w", ErrQueryNotAllowed, ErrQueryDisclosureBlocked))
		}
		// All other post-target disclosure terminal failures record fixed
		// safe failed or timeout evidence and surface the existing controlled
		// error (Issue #36).
		return attempt.navTerminalOutcome(ctx, err)
	}

	// 7. Build the parameterized SELECT from the owned FK snapshot.
	//    SELECT * FROM `<ref_schema>`.`<ref_table>` WHERE `<ref_col1>` = ? AND ... LIMIT <decimal>
	//    Identifiers are backtick-quoted with embedded backticks doubled; values
	//    are bound via database/sql placeholders; the limit is a server-clamped
	//    decimal literal so the placeholder count matches the argument count.
	var whereClauses []string
	for _, col := range matchedFK.Columns {
		whereClauses = append(whereClauses, fmt.Sprintf("%s = ?", quoteMySQLIdentifier(col.ReferencedColumn)))
	}

	query := fmt.Sprintf("SELECT * FROM %s.%s WHERE %s LIMIT %d",
		quoteMySQLIdentifier(refSchema), quoteMySQLIdentifier(refTable), strings.Join(whereClauses, " AND "), limit)

	values := make([]any, len(localValues))
	for i, v := range localValues {
		values[i] = v
	}

	// 8. Execute with timeout (same policy as Execute).
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	unregister := s.registerActiveQuery(ctx, target, identity, refSchema, "", cancel)
	defer unregister()

	// 9. Execute the bound query.
	result, err := s.executor.QueryRelatedRecords(execCtx, access.dsn, RelatedRecordsQueryInput{
		Statement: query,
		Values:    values,
		Limit:     limit,
	})
	unregister()
	if err != nil {
		return attempt.navTerminalOutcome(ctx, err)
	}

	// Producer evidence check before disclosure: malformed executor evidence
	// is an internal failure — never let Apply reclassify it as a policy
	// refusal (T8-B-R1).
	if err := validateCellTruncatedMatrix(len(result.Columns), result.Rows, result.CellTruncated); err != nil {
		return attempt.navTerminalOutcome(ctx, err)
	}

	columns, rows, applyErr := s.disclosure.Apply(plan, result.Columns, result.Rows)
	if applyErr != nil {
		if inv, ok := s.disclosure.(interface{ InvalidateTargetSchemaCache(uint64) }); ok {
			inv.InvalidateTargetSchemaCache(target.ResourceID)
		}
		return attempt.navTerminalOutcome(ctx, applyErr)
	}
	result.Columns = columns
	result.Rows = rows

	// 10. Build relation metadata from the owned FK snapshot before finalize.
	refColumns := make([]string, len(matchedFK.Columns))
	for i, col := range matchedFK.Columns {
		refColumns[i] = col.ReferencedColumn
	}

	// 11. Success: the shared finalize validates the post-Apply matrix,
	// snapshots the result, writes the success record exactly once, and runs
	// the post-finalize capability gate against the owned copy.
	rec := attempt.buildAttemptRecord(nil, model.QueryExecutionSuccess, 0, "", "")
	rec.RevealGrantIDs = collectPlanRevealGrantIDs(plan)
	owned, execID, ferr := attempt.finalizeSuccess(ctx, rec, result, req.Capabilities)
	if ferr != nil {
		return model.RelatedRecordNavigationResponse{}, ferr
	}

	return model.RelatedRecordNavigationResponse{
		ExecutionID:        execID,
		Status:             model.QueryExecutionSuccess,
		TargetResourceID:   target.ResourceID,
		Engine:             target.ConnectionContext.Engine,
		Columns:            owned.Columns,
		Rows:               owned.Rows,
		RowCount:           owned.RowCount,
		CellTruncated:      owned.CellTruncated,
		Truncated:          owned.Truncated,
		DurationMs:         s.clock.Now().Sub(start).Milliseconds(),
		LimitApplied:       limit,
		ExecutedAt:         s.clock.Now(),
		SourceDatabase:     req.Source.Database,
		SourceObject:       req.Source.Object,
		ForeignKey:         matchedFK.Name,
		ReferencedDatabase: refSchema,
		ReferencedObject:   refTable,
		ReferencedColumns:  refColumns,
	}, nil
}

// quoteMySQLIdentifier quotes a MySQL identifier with backticks and doubles
// any embedded backticks to prevent identifier injection.
func quoteMySQLIdentifier(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// validateRelatedRecordsFKMetadata checks that live FK metadata is safe to use
// for query construction. It requires at least one mapping, non-empty local and
// referenced columns, non-empty referenced schema/table, and that every mapping
// points to the same referenced schema/table.
func validateRelatedRecordsFKMetadata(fk *FKSummary) error {
	if fk == nil || len(fk.Columns) == 0 {
		return fmt.Errorf("foreign key has no column mappings")
	}
	refSchema := strings.TrimSpace(fk.Columns[0].ReferencedSchema)
	refTable := strings.TrimSpace(fk.Columns[0].ReferencedTable)
	if refSchema == "" || refTable == "" {
		return fmt.Errorf("foreign key referenced schema or table is empty")
	}
	for i, col := range fk.Columns {
		if strings.TrimSpace(col.Column) == "" {
			return fmt.Errorf("foreign key local column %d is empty", i)
		}
		if strings.TrimSpace(col.ReferencedSchema) == "" || strings.TrimSpace(col.ReferencedTable) == "" {
			return fmt.Errorf("foreign key referenced schema or table is empty at column %d", i)
		}
		if strings.TrimSpace(col.ReferencedColumn) == "" {
			return fmt.Errorf("foreign key referenced column %d is empty", i)
		}
		if !strings.EqualFold(strings.TrimSpace(col.ReferencedSchema), refSchema) || !strings.EqualFold(strings.TrimSpace(col.ReferencedTable), refTable) {
			return fmt.Errorf("foreign key maps to multiple referenced tables")
		}
	}
	return nil
}
