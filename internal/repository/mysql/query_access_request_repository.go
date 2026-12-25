// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const selectQueryAccessRequestSQL = `SELECT
	qar.id,
	qar.kind,
	qar.target_resource_id,
	COALESCE(r.display_name, ''),
	COALESCE(NULLIF(p.engine, ''), COALESCE(r.resource_subtype, '')),
	COALESCE(e.name, ''),
	COALESCE(e.tier, ''),
	qar.database_name,
	qar.schema_name,
	qar.object_name,
	qar.column_name,
	qar.requester_user_id,
	COALESCE(req_u.email, ''),
	COALESCE(req_u.display_name, ''),
	qar.actor_machine_principal_id,
	qar.reason,
	qar.requested_duration_minutes,
	qar.status,
	qar.reviewer_user_id,
	rev_u.email,
	rev_u.display_name,
	qar.decision_note,
	qar.approved_duration_minutes,
	qar.approved_at,
	qar.expires_at,
	qar.revoked_at,
	qar.created_at,
	qar.updated_at
FROM query_access_requests qar
LEFT JOIN resources r ON r.id = qar.target_resource_id
LEFT JOIN environments e ON e.id = r.environment_id
LEFT JOIN resource_profiles_database_instance p ON p.resource_id = qar.target_resource_id
LEFT JOIN users req_u ON req_u.id = qar.requester_user_id
LEFT JOIN users rev_u ON rev_u.id = qar.reviewer_user_id`

// QueryAccessRequestRepository persists controlled query access and export
// exception requests in MySQL and writes structured audit events.
type QueryAccessRequestRepository struct {
	db *sql.DB
}

// NewQueryAccessRequestRepository constructs a QueryAccessRequestRepository.
func NewQueryAccessRequestRepository(db *sql.DB) *QueryAccessRequestRepository {
	return &QueryAccessRequestRepository{db: db}
}

// HasQueryTarget reports whether targetResourceID refers to an active
// database_instance resource, matching QueryTargetRepository's target domain.
func (r *QueryAccessRequestRepository) HasQueryTarget(ctx context.Context, targetResourceID uint64) (bool, error) {
	query := `SELECT 1 FROM resources r WHERE r.id = ? AND r.resource_type = 'database_instance' AND r.archived_at IS NULL`
	args := []any{targetResourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " LIMIT 1"
	var exists int
	err := r.db.QueryRowContext(ctx, query, args...).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check query target existence: %w", err)
	}
	return true, nil
}

// GetQueryTargetTier resolves whether targetResourceID refers to an active
// in-scope database_instance and returns its effective environment tier.
func (r *QueryAccessRequestRepository) GetQueryTargetTier(ctx context.Context, targetResourceID uint64) (bool, *string, error) {
	query := `SELECT e.tier FROM resources r LEFT JOIN environments e ON e.id = r.environment_id WHERE r.id = ? AND r.resource_type = 'database_instance' AND r.archived_at IS NULL`
	args := []any{targetResourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " LIMIT 1"
	var tier sql.NullString
	err := r.db.QueryRowContext(ctx, query, args...).Scan(&tier)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("lookup query target tier: %w", err)
	}
	return true, nullStringToPtr(tier), nil
}

// GetQueryTargetInfo resolves whether targetResourceID refers to an active
// in-scope database_instance and returns its engine and environment tier.
func (r *QueryAccessRequestRepository) GetQueryTargetInfo(ctx context.Context, targetResourceID uint64) (bool, string, *string, error) {
	query := `SELECT COALESCE(NULLIF(p.engine, ''), COALESCE(r.resource_subtype, '')), e.tier
FROM resources r
LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
LEFT JOIN environments e ON e.id = r.environment_id
WHERE r.id = ? AND r.resource_type = 'database_instance' AND r.archived_at IS NULL`
	args := []any{targetResourceID}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " LIMIT 1"
	var (
		engine string
		tier   sql.NullString
	)
	err := r.db.QueryRowContext(ctx, query, args...).Scan(&engine, &tier)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil, nil
	}
	if err != nil {
		return false, "", nil, fmt.Errorf("lookup query target info: %w", err)
	}
	return true, engine, nullStringToPtr(tier), nil
}

// GetPGDefaultSchema resolves the configured default_schema for a PostgreSQL
// query connection row, returning empty string when no connection row exists.
func (r *QueryAccessRequestRepository) GetPGDefaultSchema(ctx context.Context, targetResourceID uint64, databaseName string) (string, error) {
	var defaultSchema string
	err := r.db.QueryRowContext(
		ctx,
		`SELECT default_schema
		 FROM query_target_credentials
		 WHERE resource_id = ? AND database_name = ? AND database_name COLLATE utf8mb4_0900_bin = ?
		 LIMIT 1`,
		targetResourceID, databaseName, databaseName,
	).Scan(&defaultSchema)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup pg default schema: %w", err)
	}
	return defaultSchema, nil
}

// LookupDisclosurePolicyMode returns the exact configured disclosure mode for
// the five-part canonical scope, or (mode="", found=false) when unconfigured.
func (r *QueryAccessRequestRepository) LookupDisclosurePolicyMode(ctx context.Context, targetResourceID uint64, database, schema, object, column string) (model.ResultDisclosureMode, bool, error) {
	var mode string
	err := r.db.QueryRowContext(
		ctx,
		`SELECT mode
		 FROM query_result_disclosure_policies
		 WHERE target_resource_id = ?
		   AND database_name = ?
		   AND schema_name = ?
		   AND object_name = ?
		   AND column_name = ?
		 LIMIT 1`,
		targetResourceID, database, schema, object, column,
	).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lookup disclosure policy mode: %w", err)
	}
	return model.ResultDisclosureMode(mode), true, nil
}

// HasPendingDisclosureReveal reports whether requesterUserID already has an
// active pending disclosure_reveal request for the exact column scope.
func (r *QueryAccessRequestRepository) HasPendingDisclosureReveal(ctx context.Context, requesterUserID, targetResourceID uint64, database, schema, object, column string) (bool, error) {
	var exists int
	err := r.db.QueryRowContext(
		ctx,
		`SELECT 1
		 FROM query_access_requests
		 WHERE requester_user_id = ?
		   AND target_resource_id = ?
		   AND kind = 'disclosure_reveal'
		   AND status = 'pending'
		   AND database_name = ?
		   AND database_name COLLATE utf8mb4_0900_bin = ?
		   AND schema_name = ?
		   AND object_name = ?
		   AND column_name = ?
		 LIMIT 1`,
		requesterUserID, targetResourceID, database, database, schema, object, column,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check pending disclosure reveal request: %w", err)
	}
	return true, nil
}

// Create inserts a pending query access request and returns the hydrated row.
func (r *QueryAccessRequestRepository) Create(ctx context.Context, requesterUserID uint64, input model.QueryAccessRequestCreateInput, now time.Time) (model.QueryAccessRequest, error) {
	ts := now.UTC().Truncate(time.Millisecond)
	var actorMachineID *uint64
	if pc, ok := service.PersonalMachineCallerFromContext(ctx); ok {
		id := pc.MachinePrincipalID
		actorMachineID = &id
	}
	res, err := r.db.ExecContext(
		ctx,
		`INSERT INTO query_access_requests (
			kind, target_resource_id, database_name, schema_name, object_name, column_name,
			requester_user_id, actor_machine_principal_id,
			reason, requested_duration_minutes, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		string(input.Kind),
		input.TargetResourceID,
		input.DatabaseName,
		input.SchemaName,
		input.ObjectName,
		input.ColumnName,
		requesterUserID,
		nullableUint64Ptr(actorMachineID),
		input.Reason,
		input.RequestedDurationMinutes,
		ts,
		ts,
	)
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("create query access request: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil || id <= 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("create query access request id: %w", err)
	}
	return r.GetByID(ctx, uint64(id))
}

// GetByID loads a single query access request with target and user projections
// while enforcing the caller's live AccessScope on the target resource.
func (r *QueryAccessRequestRepository) GetByID(ctx context.Context, id uint64) (model.QueryAccessRequest, error) {
	query := selectQueryAccessRequestSQL + ` WHERE qar.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	row := r.db.QueryRowContext(ctx, query, args...)
	item, err := scanQueryAccessRequest(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.QueryAccessRequest{}, service.ErrQueryAccessRequestNotFound
	}
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("get query access request: %w", err)
	}
	slice := []model.QueryAccessRequest{item}
	if err := hydrateQueryAccessApprovalWorkflows(ctx, r.db, slice); err != nil {
		return model.QueryAccessRequest{}, err
	}
	return slice[0], nil
}

func hydrateQueryAccessApprovalWorkflows(ctx context.Context, q sqlQuerier, items []model.QueryAccessRequest) error {
	if len(items) == 0 {
		return nil
	}
	var actorPtr *service.AuthenticatedUser
	if actor, ok := service.AuthenticatedActorFromContext(ctx); ok {
		a := actor
		actorPtr = &a
	}
	resIDs := make([]uint64, len(items))
	for i := range items {
		resIDs[i] = items[i].TargetResourceID
	}
	teamByRes, err := lookupResourceOwningTeamIDsBatch(ctx, q, resIDs)
	if err != nil {
		return err
	}
	metas := make([]ticketApprovalHydrationMeta, len(items))
	for i, req := range items {
		tier := req.TargetTier
		var tierPtr *string
		if tier != "" {
			tierPtr = &tier
		}
		metas[i] = ticketApprovalHydrationMeta{
			TicketID:     req.ID,
			IsPending:    req.Status == model.QueryAccessRequestStatusPending,
			RequesterID:  req.RequesterUserID,
			OwningTeamID: teamByRes[req.TargetResourceID],
			EnvTier:      tierPtr,
		}
	}
	progressMap, err := hydrateApprovalWorkflowProgressBatch(ctx, q, model.ApprovalTicketKindQueryAccess, metas, actorPtr)
	if err != nil {
		return err
	}
	for i := range items {
		if prog, ok := progressMap[items[i].ID]; ok {
			items[i].ApprovalWorkflow = prog
		}
	}
	return nil
}

// List returns up to 200 query access requests matching filter ordered newest first.
func (r *QueryAccessRequestRepository) List(ctx context.Context, filter model.QueryAccessRequestListFilter, now time.Time) ([]model.QueryAccessRequest, error) {
	var conds []string
	var args []any
	ts := now.UTC().Truncate(time.Millisecond)

	if filter.RequesterUserID != nil {
		conds = append(conds, "qar.requester_user_id = ?")
		args = append(args, *filter.RequesterUserID)
	}
	if filter.ExcludeRequesterUserID != nil {
		conds = append(conds, "qar.requester_user_id <> ?")
		args = append(args, *filter.ExcludeRequesterUserID)
	}
	if filter.CursorCreatedAt != nil && filter.CursorID != nil && *filter.CursorID > 0 {
		cursorTS := filter.CursorCreatedAt.UTC().Truncate(time.Millisecond)
		conds = append(conds, "(qar.created_at < ? OR (qar.created_at = ? AND qar.id < ?))")
		args = append(args, cursorTS, cursorTS, *filter.CursorID)
	}
	switch filter.Status {
	case "":
	case string(model.QueryAccessRequestEffectiveStatusActive):
		conds = append(conds, "qar.status = 'approved' AND qar.expires_at > ?")
		args = append(args, ts)
	case string(model.QueryAccessRequestEffectiveStatusExpired):
		conds = append(conds, "qar.status = 'approved' AND (qar.expires_at IS NULL OR qar.expires_at <= ?)")
		args = append(args, ts)
	default:
		conds = append(conds, "qar.status = ?")
		args = append(args, filter.Status)
	}
	if filter.Kind != "" {
		conds = append(conds, "qar.kind = ?")
		args = append(args, string(filter.Kind))
	}
	if filter.TargetResourceID != nil {
		conds = append(conds, "qar.target_resource_id = ?")
		args = append(args, *filter.TargetResourceID)
	}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		conds = append(conds, "("+pred+")")
		args = append(args, predArgs...)
	}

	query := selectQueryAccessRequestSQL
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += fmt.Sprintf(" ORDER BY qar.created_at DESC, qar.id DESC LIMIT %d", model.QueryAccessListLimit)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list query access requests: %w", err)
	}
	defer rows.Close()

	items := make([]model.QueryAccessRequest, 0)
	for rows.Next() {
		item, err := scanQueryAccessRequest(rows)
		if err != nil {
			return nil, fmt.Errorf("scan query access request: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate query access requests: %w", err)
	}
	if err := hydrateQueryAccessApprovalWorkflows(ctx, r.db, items); err != nil {
		return nil, err
	}
	return items, nil
}

// Cancel atomically cancels a pending request owned by requesterUserID.
func (r *QueryAccessRequestRepository) Cancel(ctx context.Context, id, requesterUserID uint64, now time.Time) (model.QueryAccessRequest, error) {
	ts := now.UTC().Truncate(time.Millisecond)
	res, err := r.db.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'canceled', updated_at = ?
		 WHERE id = ? AND requester_user_id = ? AND status = 'pending'`,
		ts, id, requesterUserID,
	)
	if err := requireQueryAccessTransition(res, err, "cancel"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	return r.GetByID(ctx, id)
}

// Approve atomically approves another operator's pending request.
func (r *QueryAccessRequestRepository) Approve(ctx context.Context, id, reviewerUserID uint64, durationMinutes int, decisionNote string, approvedAt, expiresAt time.Time) (model.QueryAccessRequest, error) {
	approvedTS := approvedAt.UTC().Truncate(time.Millisecond)
	expiresTS := expiresAt.UTC().Truncate(time.Millisecond)
	res, err := r.db.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'approved',
		     reviewer_user_id = ?,
		     decision_note = ?,
		     approved_duration_minutes = ?,
		     approved_at = ?,
		     expires_at = ?,
		     updated_at = ?
		 WHERE id = ? AND status = 'pending' AND requester_user_id <> ?`,
		reviewerUserID, decisionNote, durationMinutes, approvedTS, expiresTS, approvedTS,
		id, reviewerUserID,
	)
	if err := requireQueryAccessTransition(res, err, "approve"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	return r.GetByID(ctx, id)
}

// Reject atomically rejects another operator's pending request.
func (r *QueryAccessRequestRepository) Reject(ctx context.Context, id, reviewerUserID uint64, decisionNote string, now time.Time) (model.QueryAccessRequest, error) {
	ts := now.UTC().Truncate(time.Millisecond)
	res, err := r.db.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'rejected',
		     reviewer_user_id = ?,
		     decision_note = ?,
		     updated_at = ?
		 WHERE id = ? AND status = 'pending' AND requester_user_id <> ?`,
		reviewerUserID, decisionNote, ts,
		id, reviewerUserID,
	)
	if err := requireQueryAccessTransition(res, err, "reject"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	return r.GetByID(ctx, id)
}

// Revoke atomically revokes a currently active approved grant.
func (r *QueryAccessRequestRepository) Revoke(ctx context.Context, id, reviewerUserID uint64, decisionNote string, revokedAt time.Time) (model.QueryAccessRequest, error) {
	ts := revokedAt.UTC().Truncate(time.Millisecond)
	res, err := r.db.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'revoked',
		     reviewer_user_id = ?,
		     decision_note = ?,
		     revoked_at = ?,
		     updated_at = ?
		 WHERE id = ? AND status = 'approved' AND expires_at > ?`,
		reviewerUserID, decisionNote, ts, ts,
		id, ts,
	)
	if err := requireQueryAccessTransition(res, err, "revoke"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	return r.GetByID(ctx, id)
}

// ListActiveGrantsForTargets fetches the latest active grant per
// (target_resource_id, kind) for requesterUserID in one batched query.
func (r *QueryAccessRequestRepository) ListActiveGrantsForTargets(ctx context.Context, requesterUserID uint64, targetResourceIDs []uint64, now time.Time) (map[uint64][]model.QueryAccessGrantSummary, error) {
	if requesterUserID == 0 || len(targetResourceIDs) == 0 {
		return nil, nil
	}
	seenIDs := make(map[uint64]struct{}, len(targetResourceIDs))
	uniqueIDs := make([]uint64, 0, len(targetResourceIDs))
	for _, id := range targetResourceIDs {
		if id == 0 {
			continue
		}
		if _, dup := seenIDs[id]; !dup {
			seenIDs[id] = struct{}{}
			uniqueIDs = append(uniqueIDs, id)
		}
	}
	if len(uniqueIDs) == 0 {
		return nil, nil
	}

	ts := now.UTC().Truncate(time.Millisecond)
	args := make([]any, 0, len(uniqueIDs)+2)
	args = append(args, requesterUserID)
	for _, id := range uniqueIDs {
		args = append(args, id)
	}
	args = append(args, ts)

	query := `SELECT id, target_resource_id, kind, database_name, approved_at, expires_at
FROM query_access_requests
WHERE requester_user_id = ?
  AND target_resource_id IN (` + buildInClause(len(uniqueIDs)) + `)
  AND kind IN ('target_access', 'export_exception')
  AND status = 'approved'
  AND expires_at > ?
ORDER BY expires_at DESC, approved_at DESC, id DESC`

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list active query access grants: %w", err)
	}
	defer rows.Close()

	type targetKind struct {
		targetID uint64
		kind     model.QueryAccessRequestKind
	}
	seenKind := make(map[targetKind]struct{})
	result := make(map[uint64][]model.QueryAccessGrantSummary)
	for rows.Next() {
		var (
			id         uint64
			targetID   uint64
			kind       string
			dbName     string
			approvedAt sql.NullTime
			expiresAt  sql.NullTime
		)
		if err := rows.Scan(&id, &targetID, &kind, &dbName, &approvedAt, &expiresAt); err != nil {
			return nil, fmt.Errorf("scan active query access grant: %w", err)
		}
		if !approvedAt.Valid || !expiresAt.Valid {
			continue
		}
		k := model.QueryAccessRequestKind(kind)
		key := targetKind{targetID: targetID, kind: k}
		if _, exists := seenKind[key]; exists {
			continue
		}
		seenKind[key] = struct{}{}
		result[targetID] = append(result[targetID], model.QueryAccessGrantSummary{
			RequestID:    id,
			Kind:         k,
			DatabaseName: dbName,
			ApprovedAt:   approvedAt.Time.UTC(),
			ExpiresAt:    expiresAt.Time.UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active query access grants: %w", err)
	}
	return result, nil
}

// ListActiveRevealGrants returns active, unexpired, non-revoked disclosure_reveal
// grants for the exact (callerUserID, targetResourceID, databaseName) tuple.
func (r *QueryAccessRequestRepository) ListActiveRevealGrants(
	ctx context.Context,
	callerUserID, targetResourceID uint64,
	databaseName string,
	now time.Time,
) ([]model.QueryDisclosureRevealGrant, error) {
	if callerUserID == 0 || targetResourceID == 0 || databaseName == "" {
		return nil, nil
	}
	nowUTC := now.UTC()
	rows, err := r.db.QueryContext(
		ctx,
		`SELECT id, requester_user_id, target_resource_id, database_name, schema_name, object_name, column_name, expires_at
		 FROM query_access_requests
		 WHERE requester_user_id = ?
		   AND target_resource_id = ?
		   AND kind = 'disclosure_reveal'
		   AND status = 'approved'
		   AND database_name = ?
		   AND database_name COLLATE utf8mb4_0900_bin = ?
		   AND revoked_at IS NULL
		   AND expires_at > ?
		 ORDER BY expires_at DESC, id DESC`,
		callerUserID, targetResourceID, databaseName, databaseName, nowUTC,
	)
	if err != nil {
		return nil, fmt.Errorf("list active disclosure reveal grants: %w", err)
	}
	defer rows.Close()

	grants := make([]model.QueryDisclosureRevealGrant, 0)
	for rows.Next() {
		var (
			g         model.QueryDisclosureRevealGrant
			expiresAt sql.NullTime
		)
		if err := rows.Scan(
			&g.RequestID,
			&g.RequesterUserID,
			&g.TargetResourceID,
			&g.DatabaseName,
			&g.SchemaName,
			&g.ObjectName,
			&g.ColumnName,
			&expiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan active disclosure reveal grant: %w", err)
		}
		if !expiresAt.Valid {
			continue
		}
		exp := expiresAt.Time.UTC()
		if !exp.After(nowUTC) {
			continue
		}
		g.ExpiresAt = exp
		grants = append(grants, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active disclosure reveal grants: %w", err)
	}
	return grants, nil
}

// InsertAuditEventWithChanges writes a structured audit_events entry using the
// shared MySQL audit helper.
func (r *QueryAccessRequestRepository) InsertAuditEventWithChanges(ctx context.Context, actorUserID uint64, targetResourceID uint64, eventType string, result string, changes []model.AuditChange) error {
	return insertAuditEventWithChanges(ctx, r.db, actorUserID, targetResourceID, eventType, result, changes)
}

// CreateWithAudit creates a pending request and records its audit event in one transaction.
func (r *QueryAccessRequestRepository) CreateWithAudit(
	ctx context.Context,
	requesterUserID uint64,
	input model.QueryAccessRequestCreateInput,
	now time.Time,
	eventType, result string,
	changes []model.AuditChange,
) (model.QueryAccessRequest, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("begin create query access request tx: %w", err)
	}
	defer tx.Rollback()

	ts := now.UTC().Truncate(time.Millisecond)
	var actorMachineID *uint64
	if pc, ok := service.PersonalMachineCallerFromContext(ctx); ok {
		id := pc.MachinePrincipalID
		actorMachineID = &id
	}
	if input.Kind == model.QueryAccessRequestKindDisclosureReveal {
		// Serialize concurrent reveal submissions for the same requester on the
		// existing user row before checking pending duplicates so InnoDB empty-range
		// gap locks cannot deadlock into a 500 instead of clean 201 + 409 outcomes.
		var lockedUserID uint64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id = ? FOR UPDATE`, requesterUserID).Scan(&lockedUserID); err != nil {
			return model.QueryAccessRequest{}, fmt.Errorf("lock requester user for disclosure reveal: %w", err)
		}
		var dup int
		err := tx.QueryRowContext(
			ctx,
			`SELECT 1
			 FROM query_access_requests
			 WHERE requester_user_id = ?
			   AND target_resource_id = ?
			   AND kind = 'disclosure_reveal'
			   AND status = 'pending'
			   AND database_name = ?
			   AND database_name COLLATE utf8mb4_0900_bin = ?
			   AND schema_name = ?
			   AND object_name = ?
			   AND column_name = ?
			 LIMIT 1 FOR UPDATE`,
			requesterUserID, input.TargetResourceID,
			input.DatabaseName, input.DatabaseName,
			input.SchemaName, input.ObjectName, input.ColumnName,
		).Scan(&dup)
		if err == nil {
			return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return model.QueryAccessRequest{}, fmt.Errorf("check duplicate pending disclosure reveal: %w", err)
		}
	}
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO query_access_requests (
			kind, target_resource_id, database_name, schema_name, object_name, column_name,
			requester_user_id, actor_machine_principal_id,
			reason, requested_duration_minutes, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		string(input.Kind),
		input.TargetResourceID,
		input.DatabaseName,
		input.SchemaName,
		input.ObjectName,
		input.ColumnName,
		requesterUserID,
		nullableUint64Ptr(actorMachineID),
		input.Reason,
		input.RequestedDurationMinutes,
		ts,
		ts,
	)
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("create query access request: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil || id <= 0 {
		return model.QueryAccessRequest{}, fmt.Errorf("create query access request id: %w", err)
	}
	requestID := uint64(id)
	auditChanges := append([]model.AuditChange{{Field: "requestId", Operation: model.AuditChangeAdd, After: requestID}}, changes...)
	if actorMachineID != nil && *actorMachineID > 0 {
		auditChanges = append(auditChanges, model.AuditChange{Field: "requesterUserId", Operation: model.AuditChangeAdd, After: requesterUserID})
		targetID := input.TargetResourceID
		if err := insertOperationalMachineAuditTx(ctx, tx, *actorMachineID, &targetID, eventType, auditChanges); err != nil {
			return model.QueryAccessRequest{}, err
		}
	} else {
		if err := insertAuditEventWithChanges(ctx, tx, requesterUserID, input.TargetResourceID, eventType, result, auditChanges); err != nil {
			return model.QueryAccessRequest{}, err
		}
	}

	// Match configurable multi-stage approval workflow policy (safe non-prod auto-approve or serial steps).
	var envTierNull sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT e.tier
		FROM resources r
		LEFT JOIN environments e ON e.id = r.environment_id
		WHERE r.id = ?
	`, input.TargetResourceID).Scan(&envTierNull); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return model.QueryAccessRequest{}, fmt.Errorf("lookup target tier for query access workflow: %w", err)
	}
	matchIn := model.ApprovalWorkflowMatchInput{
		TicketKind:      model.ApprovalTicketKindQueryAccess,
		EnvironmentTier: nullStringToPtr(envTierNull),
		HasPII:          input.Kind == model.QueryAccessRequestKindDisclosureReveal,
		IsAgentOrigin:   actorMachineID != nil && *actorMachineID > 0,
	}
	matchedPolicy, err := matchApprovalWorkflowPolicyTx(ctx, tx, matchIn)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	if matchedPolicy != nil {
		if matchedPolicy.CanAutoApproveSafely(matchIn) {
			if _, _, err := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindQueryAccess, requestID, matchedPolicy, true, ts); err != nil {
				return model.QueryAccessRequest{}, err
			}
			expiresTS := ts.Add(time.Duration(input.RequestedDurationMinutes) * time.Minute)
			if _, err := tx.ExecContext(ctx, `
				UPDATE query_access_requests
				SET status = 'approved',
				    reviewer_user_id = NULL,
				    decision_note = ?,
				    approved_duration_minutes = ?,
				    approved_at = ?,
				    expires_at = ?,
				    updated_at = ?
				WHERE id = ?
			`, model.ApprovalAutoApprovedDecisionNote, input.RequestedDurationMinutes, ts, expiresTS, ts, requestID); err != nil {
				return model.QueryAccessRequest{}, fmt.Errorf("auto-approve query access request: %w", err)
			}
			autoAudit := []model.AuditChange{
				{Field: "requestId", Operation: model.AuditChangeUpdate, After: requestID},
				{Field: "status", Operation: model.AuditChangeUpdate, Before: string(model.QueryAccessRequestStatusPending), After: string(model.QueryAccessRequestStatusApproved)},
				{Field: "approvalWorkflow.policyId", Operation: model.AuditChangeAdd, After: matchedPolicy.ID},
				{Field: "approvalWorkflow.policyName", Operation: model.AuditChangeAdd, After: matchedPolicy.Name},
				{Field: "approvalWorkflow.autoApproved", Operation: model.AuditChangeAdd, After: true},
			}
			if err := insertAuditEventWithChanges(ctx, tx, requesterUserID, input.TargetResourceID, "approval_workflow.auto_approved", "approved", autoAudit); err != nil {
				return model.QueryAccessRequest{}, err
			}
		} else if len(matchedPolicy.Stages) > 0 {
			if _, _, err := materializeApprovalWorkflowStepsTx(ctx, tx, model.ApprovalTicketKindQueryAccess, requestID, matchedPolicy, false, ts); err != nil {
				return model.QueryAccessRequest{}, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("commit create query access request tx: %w", err)
	}
	return r.GetByID(ctx, requestID)
}

// CancelWithAudit atomically cancels a pending request and records its audit event in one transaction.
func (r *QueryAccessRequestRepository) CancelWithAudit(
	ctx context.Context,
	id, requesterUserID, targetResourceID uint64,
	now time.Time,
	eventType, result string,
	changes []model.AuditChange,
) (model.QueryAccessRequest, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("begin cancel query access request tx: %w", err)
	}
	defer tx.Rollback()

	ts := now.UTC().Truncate(time.Millisecond)
	if err := skipPendingApprovalStepsTx(ctx, tx, model.ApprovalTicketKindQueryAccess, id, "query_access_canceled", ts); err != nil {
		return model.QueryAccessRequest{}, err
	}
	res, err := tx.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'canceled', updated_at = ?
		 WHERE id = ? AND requester_user_id = ? AND status = 'pending'`,
		ts, id, requesterUserID,
	)
	if err := requireQueryAccessTransition(res, err, "cancel"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := insertAuditEventWithChanges(ctx, tx, requesterUserID, targetResourceID, eventType, result, changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("commit cancel query access request tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

// ApproveWithAudit atomically approves another operator's pending request and records its audit event in one transaction.
func (r *QueryAccessRequestRepository) ApproveWithAudit(
	ctx context.Context,
	id, reviewerUserID, targetResourceID uint64,
	durationMinutes int,
	decisionNote string,
	approvedAt, expiresAt time.Time,
	eventType, result string,
	changes []model.AuditChange,
) (model.QueryAccessRequest, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("begin approve query access request tx: %w", err)
	}
	defer tx.Rollback()

	approvedTS := approvedAt.UTC().Truncate(time.Millisecond)
	expiresTS := expiresAt.UTC().Truncate(time.Millisecond)

	var (
		lockedRequesterID uint64
		lockedStatus      string
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT requester_user_id, status
		FROM query_access_requests
		WHERE id = ?
		FOR UPDATE
	`, id).Scan(&lockedRequesterID, &lockedStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessRequestNotFound
		}
		return model.QueryAccessRequest{}, fmt.Errorf("lock query access request for approve: %w", err)
	}
	actor, hasActor := service.AuthenticatedActorFromContext(ctx)
	if !hasActor {
		actor = service.AuthenticatedUser{ID: reviewerUserID, Role: "admin"}
	}
	owningTeamID, err := lookupResourceOwningTeamIDTx(ctx, tx, targetResourceID)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindQueryAccess, id)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	curStep, nextStep := findCurrentPendingApprovalStep(workflowSteps)
	if curStep == nil {
		if actor.Role != "admin" {
			return model.QueryAccessRequest{}, service.ErrQueryAccessForbidden
		}
		if lockedRequesterID == reviewerUserID {
			return model.QueryAccessRequest{}, service.ErrQueryAccessSelfApprovalForbidden
		}
		if lockedStatus != string(model.QueryAccessRequestStatusPending) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, nil, service.ErrQueryAccessRequestConflict); err != nil {
			return model.QueryAccessRequest{}, err
		}
	} else {
		if lockedRequesterID == reviewerUserID {
			return model.QueryAccessRequest{}, service.ErrQueryAccessSelfApprovalForbidden
		}
		if lockedStatus != string(model.QueryAccessRequestStatusPending) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, curStep, service.ErrQueryAccessRequestConflict); err != nil {
			return model.QueryAccessRequest{}, err
		}
		if curStep.RequireDistinctApprover && actorAlreadyApprovedPriorStage(workflowSteps, reviewerUserID, curStep.StageOrder) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessSelfApprovalForbidden
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, reviewerUserID)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !checkStageApproverEligibility(actor, *curStep, owningTeamID, userTeamRoles) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessForbidden
		}
	}

	if curStep != nil && nextStep != nil {
		tsStr := formatMySQLUTC(approvedTS)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			SET status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
			WHERE id = ? AND status = 'pending'
		`, reviewerUserID, tsStr, decisionNote, tsStr, curStep.ID); err != nil {
			return model.QueryAccessRequest{}, fmt.Errorf("approve query access workflow step: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE query_access_requests SET updated_at = ? WHERE id = ?`, approvedTS, id); err != nil {
			return model.QueryAccessRequest{}, fmt.Errorf("touch query access request on stage approve: %w", err)
		}
		stageAudit := []model.AuditChange{
			{Field: "requestId", Operation: model.AuditChangeUpdate, After: id},
			{Field: "approvalWorkflow.stageOrder", Operation: model.AuditChangeUpdate, After: curStep.StageOrder},
			{Field: "approvalWorkflow.stageLabel", Operation: model.AuditChangeAdd, After: curStep.StageLabel},
			{Field: "approvalWorkflow.nextStageOrder", Operation: model.AuditChangeAdd, After: nextStep.StageOrder},
		}
		if err := insertAuditEventWithChanges(ctx, tx, reviewerUserID, targetResourceID, "approval_workflow.stage_approved", "approved", stageAudit); err != nil {
			return model.QueryAccessRequest{}, err
		}
		if err := tx.Commit(); err != nil {
			return model.QueryAccessRequest{}, fmt.Errorf("commit stage approve query access tx: %w", err)
		}
		return r.GetByID(ctx, id)
	}
	if curStep != nil {
		tsStr := formatMySQLUTC(approvedTS)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			SET status = 'approved', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
			WHERE id = ? AND status = 'pending'
		`, reviewerUserID, tsStr, decisionNote, tsStr, curStep.ID); err != nil {
			return model.QueryAccessRequest{}, fmt.Errorf("approve final query access workflow step: %w", err)
		}
	}

	res, err := tx.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'approved',
		     reviewer_user_id = ?,
		     decision_note = ?,
		     approved_duration_minutes = ?,
		     approved_at = ?,
		     expires_at = ?,
		     updated_at = ?
		 WHERE id = ? AND status = 'pending' AND requester_user_id <> ?`,
		reviewerUserID, decisionNote, durationMinutes, approvedTS, expiresTS, approvedTS,
		id, reviewerUserID,
	)
	if err := requireQueryAccessTransition(res, err, "approve"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := insertAuditEventWithChanges(ctx, tx, reviewerUserID, targetResourceID, eventType, result, changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("commit approve query access request tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

// RejectWithAudit atomically rejects another operator's pending request and records its audit event in one transaction.
func (r *QueryAccessRequestRepository) RejectWithAudit(
	ctx context.Context,
	id, reviewerUserID, targetResourceID uint64,
	decisionNote string,
	now time.Time,
	eventType, result string,
	changes []model.AuditChange,
) (model.QueryAccessRequest, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("begin reject query access request tx: %w", err)
	}
	defer tx.Rollback()

	ts := now.UTC().Truncate(time.Millisecond)
	var (
		lockedRequesterID uint64
		lockedStatus      string
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT requester_user_id, status
		FROM query_access_requests
		WHERE id = ?
		FOR UPDATE
	`, id).Scan(&lockedRequesterID, &lockedStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessRequestNotFound
		}
		return model.QueryAccessRequest{}, fmt.Errorf("lock query access request for reject: %w", err)
	}
	actor, hasActor := service.AuthenticatedActorFromContext(ctx)
	if !hasActor {
		actor = service.AuthenticatedUser{ID: reviewerUserID, Role: "admin"}
	}
	owningTeamID, err := lookupResourceOwningTeamIDTx(ctx, tx, targetResourceID)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	workflowSteps, err := loadLatestApprovalStepsForUpdateTx(ctx, tx, model.ApprovalTicketKindQueryAccess, id)
	if err != nil {
		return model.QueryAccessRequest{}, err
	}
	curStep, _ := findCurrentPendingApprovalStep(workflowSteps)
	if curStep == nil {
		if actor.Role != "admin" {
			return model.QueryAccessRequest{}, service.ErrQueryAccessForbidden
		}
		if lockedRequesterID == reviewerUserID {
			return model.QueryAccessRequest{}, service.ErrQueryAccessSelfApprovalForbidden
		}
		if lockedStatus != string(model.QueryAccessRequestStatusPending) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, nil, service.ErrQueryAccessRequestConflict); err != nil {
			return model.QueryAccessRequest{}, err
		}
	} else {
		if lockedRequesterID == reviewerUserID {
			return model.QueryAccessRequest{}, service.ErrQueryAccessSelfApprovalForbidden
		}
		if lockedStatus != string(model.QueryAccessRequestStatusPending) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessRequestConflict
		}
		if err := verifyExpectedWorkflowStepTx(ctx, curStep, service.ErrQueryAccessRequestConflict); err != nil {
			return model.QueryAccessRequest{}, err
		}
		userTeamRoles, err := lookupUserTeamRolesQ(ctx, tx, reviewerUserID)
		if err != nil {
			return model.QueryAccessRequest{}, err
		}
		if !checkStageApproverEligibility(actor, *curStep, owningTeamID, userTeamRoles) {
			return model.QueryAccessRequest{}, service.ErrQueryAccessForbidden
		}
		tsStr := formatMySQLUTC(ts)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			SET status = 'rejected', decided_by_user_id = ?, decided_at = ?, decision_note = ?, updated_at = ?
			WHERE id = ? AND status = 'pending'
		`, reviewerUserID, tsStr, decisionNote, tsStr, curStep.ID); err != nil {
			return model.QueryAccessRequest{}, fmt.Errorf("reject query access workflow step: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE approval_workflow_steps
			SET status = 'skipped', decision_note = 'prior_stage_rejected', decided_at = ?, updated_at = ?
			WHERE ticket_kind = ? AND ticket_id = ? AND workflow_round = ? AND status = 'pending'
		`, tsStr, tsStr, model.ApprovalTicketKindQueryAccess, id, curStep.WorkflowRound); err != nil {
			return model.QueryAccessRequest{}, fmt.Errorf("skip remaining query access workflow steps: %w", err)
		}
	}

	res, err := tx.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'rejected',
		     reviewer_user_id = ?,
		     decision_note = ?,
		     updated_at = ?
		 WHERE id = ? AND status = 'pending' AND requester_user_id <> ?`,
		reviewerUserID, decisionNote, ts,
		id, reviewerUserID,
	)
	if err := requireQueryAccessTransition(res, err, "reject"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := insertAuditEventWithChanges(ctx, tx, reviewerUserID, targetResourceID, eventType, result, changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("commit reject query access request tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

// RevokeWithAudit atomically revokes a currently active approved grant and records its audit event in one transaction.
func (r *QueryAccessRequestRepository) RevokeWithAudit(
	ctx context.Context,
	id, reviewerUserID, targetResourceID uint64,
	decisionNote string,
	revokedAt time.Time,
	eventType, result string,
	changes []model.AuditChange,
) (model.QueryAccessRequest, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("begin revoke query access request tx: %w", err)
	}
	defer tx.Rollback()

	ts := revokedAt.UTC().Truncate(time.Millisecond)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE query_access_requests
		 SET status = 'revoked',
		     reviewer_user_id = ?,
		     decision_note = ?,
		     revoked_at = ?,
		     updated_at = ?
		 WHERE id = ? AND status = 'approved' AND expires_at > ?`,
		reviewerUserID, decisionNote, ts, ts,
		id, ts,
	)
	if err := requireQueryAccessTransition(res, err, "revoke"); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := insertAuditEventWithChanges(ctx, tx, reviewerUserID, targetResourceID, eventType, result, changes); err != nil {
		return model.QueryAccessRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.QueryAccessRequest{}, fmt.Errorf("commit revoke query access request tx: %w", err)
	}
	return r.GetByID(ctx, id)
}

type queryAccessRequestScanner interface {
	Scan(dest ...any) error
}

func scanQueryAccessRequest(row queryAccessRequestScanner) (model.QueryAccessRequest, error) {
	var (
		item                    model.QueryAccessRequest
		kind                    string
		status                  string
		actorMachineID          nullableUint64
		reviewerUserID          nullableUint64
		reviewerEmail           sql.NullString
		reviewerDisplayName     sql.NullString
		approvedDurationMinutes sql.NullInt64
		approvedAt              sql.NullTime
		expiresAt               sql.NullTime
		revokedAt               sql.NullTime
	)
	if err := row.Scan(
		&item.ID,
		&kind,
		&item.TargetResourceID,
		&item.TargetDisplayName,
		&item.TargetEngine,
		&item.TargetEnvironment,
		&item.TargetTier,
		&item.DatabaseName,
		&item.SchemaName,
		&item.ObjectName,
		&item.ColumnName,
		&item.RequesterUserID,
		&item.RequesterEmail,
		&item.RequesterDisplayName,
		&actorMachineID,
		&item.Reason,
		&item.RequestedDurationMinutes,
		&status,
		&reviewerUserID,
		&reviewerEmail,
		&reviewerDisplayName,
		&item.DecisionNote,
		&approvedDurationMinutes,
		&approvedAt,
		&expiresAt,
		&revokedAt,
		&item.CreatedAt,
		&item.UpdatedAt,
	); err != nil {
		return model.QueryAccessRequest{}, err
	}
	item.Kind = model.QueryAccessRequestKind(kind)
	item.Status = model.QueryAccessRequestStatus(status)
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	if actorMachineID.Valid {
		mid := actorMachineID.Uint64
		item.ActorMachinePrincipalID = &mid
	}
	if reviewerUserID.Valid {
		uid := reviewerUserID.Uint64
		item.ReviewerUserID = &uid
	}
	if reviewerEmail.Valid && reviewerEmail.String != "" {
		email := reviewerEmail.String
		item.ReviewerEmail = &email
	}
	if reviewerDisplayName.Valid && reviewerDisplayName.String != "" {
		dn := reviewerDisplayName.String
		item.ReviewerDisplayName = &dn
	}
	if approvedDurationMinutes.Valid {
		mins := int(approvedDurationMinutes.Int64)
		item.ApprovedDurationMinutes = &mins
	}
	if approvedAt.Valid {
		t := approvedAt.Time.UTC()
		item.ApprovedAt = &t
	}
	if expiresAt.Valid {
		t := expiresAt.Time.UTC()
		item.ExpiresAt = &t
	}
	if revokedAt.Valid {
		t := revokedAt.Time.UTC()
		item.RevokedAt = &t
	}
	return item, nil
}

func requireQueryAccessTransition(res sql.Result, err error, action string) error {
	if err != nil {
		return fmt.Errorf("%s query access request: %w", action, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s query access request rows affected: %w", action, err)
	}
	if rows == 0 {
		return service.ErrQueryAccessRequestConflict
	}
	return nil
}
