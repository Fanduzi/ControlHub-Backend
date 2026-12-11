package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// GovernanceWindowRepository persists scoped maintenance_window and
// change_freeze governance windows strictly separated from alert_silences.
type GovernanceWindowRepository struct {
	db *sql.DB
}

// NewGovernanceWindowRepository constructs a MySQL-backed GovernanceWindowRepository.
func NewGovernanceWindowRepository(db *sql.DB) *GovernanceWindowRepository {
	return &GovernanceWindowRepository{db: db}
}

const governanceWindowSelectCols = `
	w.id, w.window_kind, w.name, w.reason, w.suppress_alerts, w.block_changes, w.allow_emergency_override,
	w.scope_environment_id, w.scope_owner_id, w.team_id, w.resource_id,
	w.starts_at, w.ends_at, w.created_by_user_id, w.cancelled_by_user_id, w.cancelled_at,
	w.created_at, w.updated_at, e.name, e.tier, t.name
`

const governanceWindowFrom = `
	from governance_windows w
	left join environments e on e.id = w.scope_environment_id
	left join teams t on t.id = w.team_id
`

// ListActiveMaintenanceWindowsAt loads active maintenance_window rows with
// suppress_alerts=1 for PagingGate evaluation. Explicitly excludes change_freeze ([W1-P0-1]).
func (r *GovernanceWindowRepository) ListActiveMaintenanceWindowsAt(ctx context.Context, now time.Time) ([]model.GovernanceWindow, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	rows, err := r.db.QueryContext(ctx, `
		select id, window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
		       scope_environment_id, scope_owner_id, team_id, resource_id,
		       starts_at, ends_at, created_by_user_id, cancelled_by_user_id, cancelled_at,
		       created_at, updated_at
		from governance_windows
		where window_kind = 'maintenance_window'
		  and suppress_alerts = 1
		  and cancelled_at is null
		  and starts_at <= ?
		  and ends_at > ?
		order by id asc
	`, nowUTC, nowUTC)
	if err != nil {
		return nil, fmt.Errorf("list active maintenance windows: %w", err)
	}
	defer rows.Close()

	out := make([]model.GovernanceWindow, 0)
	for rows.Next() {
		w, scanErr := scanGovernanceWindowBase(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ListActiveChangeFreezesAt loads currently active change_freeze windows (used
// for read-only dry-run previews; mutating checks use listActiveChangeFreezesForShareTx).
func (r *GovernanceWindowRepository) ListActiveChangeFreezesAt(ctx context.Context, now time.Time) ([]model.GovernanceWindow, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	rows, err := r.db.QueryContext(ctx, `
		select id, window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
		       scope_environment_id, scope_owner_id, team_id, resource_id,
		       starts_at, ends_at, created_by_user_id, cancelled_by_user_id, cancelled_at,
		       created_at, updated_at
		from governance_windows
		where window_kind = 'change_freeze'
		  and block_changes = 1
		  and cancelled_at is null
		  and starts_at <= ?
		  and ends_at > ?
		order by id asc
	`, nowUTC, nowUTC)
	if err != nil {
		return nil, fmt.Errorf("list active change freezes: %w", err)
	}
	defer rows.Close()

	out := make([]model.GovernanceWindow, 0)
	for rows.Next() {
		w, scanErr := scanGovernanceWindowBase(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ListGovernanceWindows returns governance windows visible to the caller.
// Scoped callers see in-scope windows PLUS global change_freeze windows (so they
// can see why their deploys are frozen) while non-global out-of-scope windows remain hidden.
func (r *GovernanceWindowRepository) ListGovernanceWindows(ctx context.Context, q model.GovernanceWindowListQuery, now time.Time) ([]model.GovernanceWindow, error) {
	var conds []string
	var args []any

	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "w.scope_environment_id", "w.scope_owner_id", "w.team_id"); restricted {
		// Global windows (all scope dimensions NULL) are visible read-only to all
		// operators so teams know when a workspace-wide freeze or maintenance is active.
		globalPred := "(w.scope_environment_id is null and w.scope_owner_id is null and w.team_id is null and w.resource_id is null)"
		conds = append(conds, "("+pred+" or "+globalPred+")")
		args = append(args, predArgs...)
	}
	if q.WindowKind != "" {
		conds = append(conds, "w.window_kind = ?")
		args = append(args, q.WindowKind)
	}
	if q.ActiveOnly {
		nowUTC := now.UTC().Truncate(time.Microsecond)
		conds = append(conds, "w.cancelled_at is null and w.starts_at <= ? and w.ends_at > ?")
		args = append(args, nowUTC, nowUTC)
	}
	if q.EnvironmentID != nil {
		conds = append(conds, "w.scope_environment_id = ?")
		args = append(args, *q.EnvironmentID)
	}
	if q.TeamID != nil {
		conds = append(conds, "w.team_id = ?")
		args = append(args, *q.TeamID)
	}
	if q.ResourceID != nil {
		conds = append(conds, "w.resource_id = ?")
		args = append(args, *q.ResourceID)
	}

	whereClause := ""
	if len(conds) > 0 {
		whereClause = " where " + strings.Join(conds, " and ")
	}
	rows, err := r.db.QueryContext(ctx, `
		select `+governanceWindowSelectCols+governanceWindowFrom+whereClause+`
		order by w.ends_at desc, w.id desc
		limit 200
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list governance windows: %w", err)
	}
	defer rows.Close()

	items := make([]model.GovernanceWindow, 0)
	for rows.Next() {
		item, scanErr := scanGovernanceWindowJoined(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetGovernanceWindowByID returns one visible governance window or 404 out-of-scope.
func (r *GovernanceWindowRepository) GetGovernanceWindowByID(ctx context.Context, id uint64) (*model.GovernanceWindow, error) {
	query := `select ` + governanceWindowSelectCols + governanceWindowFrom + ` where w.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "w.scope_environment_id", "w.scope_owner_id", "w.team_id"); restricted {
		globalPred := "(w.scope_environment_id is null and w.scope_owner_id is null and w.team_id is null and w.resource_id is null)"
		query += " and (" + pred + " or " + globalPred + ")"
		args = append(args, predArgs...)
	}
	item, err := scanGovernanceWindowJoined(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrGovernanceWindowNotFound
		}
		return nil, fmt.Errorf("get governance window: %w", err)
	}
	return &item, nil
}

// CreateGovernanceWindowWithAudit validates all scope bindings, enforces
// admin-only/MFA rules on global or production change freezes, persists the
// window, and writes atomic operational audit + outbox records.
func (r *GovernanceWindowRepository) CreateGovernanceWindowWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	req model.GovernanceWindowCreateRequest,
	suppressAlerts, blockChanges, allowOverride bool,
	now time.Time,
) (model.GovernanceWindow, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("begin create governance window tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	resolved, err := resolveAndValidateGovernanceScopeTx(
		ctx, tx, req.ResourceID, req.ScopeEnvironmentID, req.ScopeOwnerID, req.TeamID,
		service.ErrGovernanceWindowNotFound,
	)
	if err != nil {
		return model.GovernanceWindow{}, err
	}

	isGlobal := resolved.EnvironmentID == nil && resolved.OwnerID == nil && resolved.TeamID == nil && resolved.ResourceID == nil
	isProd := resolved.EnvironmentTier != nil && *resolved.EnvironmentTier == model.EnvironmentTierProduction
	if isGlobal && actor.Role != "admin" {
		return model.GovernanceWindow{}, service.ErrQueryCredentialForbidden
	}
	if req.WindowKind == model.GovernanceWindowKindChangeFreeze && (isGlobal || isProd) {
		if actor.Role != "admin" {
			return model.GovernanceWindow{}, service.ErrQueryCredentialForbidden
		}
		if err := service.RequireMFAForProductionTier(ctx, resolved.EnvironmentTier); err != nil {
			return model.GovernanceWindow{}, err
		}
	} else if isProd || isGlobal {
		if err := service.RequireMFAForProductionTier(ctx, resolved.EnvironmentTier); err != nil {
			return model.GovernanceWindow{}, err
		}
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			scope_environment_id, scope_owner_id, team_id, resource_id,
			starts_at, ends_at, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, req.WindowKind, req.Name, req.Reason, boolToTinyInt(suppressAlerts), boolToTinyInt(blockChanges), boolToTinyInt(allowOverride),
		nullableUint64Ptr(resolved.EnvironmentID), nullableUint64Ptr(resolved.OwnerID),
		nullableUint64Ptr(resolved.TeamID), nullableUint64Ptr(resolved.ResourceID),
		req.StartsAt.UTC().Truncate(time.Microsecond), req.EndsAt.UTC().Truncate(time.Microsecond),
		actor.ID, nowUTC, nowUTC)
	if err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("insert governance window: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.GovernanceWindow{}, err
	}
	winID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "governanceWindow.id", Operation: model.AuditChangeAdd, After: winID},
		{Field: "governanceWindow.windowKind", Operation: model.AuditChangeAdd, After: req.WindowKind},
		{Field: "governanceWindow.name", Operation: model.AuditChangeAdd, After: req.Name},
		{Field: "governanceWindow.suppressAlerts", Operation: model.AuditChangeAdd, After: suppressAlerts},
		{Field: "governanceWindow.blockChanges", Operation: model.AuditChangeAdd, After: blockChanges},
		{Field: "governanceWindow.startsAt", Operation: model.AuditChangeAdd, After: req.StartsAt.UTC().Format(time.RFC3339)},
		{Field: "governanceWindow.endsAt", Operation: model.AuditChangeAdd, After: req.EndsAt.UTC().Format(time.RFC3339)},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, resolved.ResourceID, "governance_window.created", changes); err != nil {
		return model.GovernanceWindow{}, err
	}

	actorID := actor.ID
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventGovernanceWindowCreated,
		OccurredAt:       nowUTC,
		ActorUserID:      &actorID,
		TargetResourceID: resolved.ResourceID,
		EntityType:       "governance_window",
		EntityID:         winID,
		Title:            req.Name,
		WindowKind:       req.WindowKind,
		Status:           "active",
		ConsolePath:      fmt.Sprintf("/governance-windows/%d", winID),
	})
	if err != nil {
		return model.GovernanceWindow{}, err
	}
	dedupeKey := fmt.Sprintf("governance_window:%d:created", winID)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "governance_window", model.WebhookEventGovernanceWindowCreated, winID, 1, dedupeKey, resolved.TeamID, payloadJSON); err != nil {
		return model.GovernanceWindow{}, err
	}

	created, err := loadGovernanceWindowTx(ctx, tx, winID)
	if err != nil {
		return model.GovernanceWindow{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("commit create governance window tx: %w", err)
	}
	return created, nil
}

// CancelGovernanceWindowWithAudit locks the window FOR UPDATE, checks scope &
// admin/MFA rules, marks cancelled_at, and writes atomic audit + outbox records.
func (r *GovernanceWindowRepository) CancelGovernanceWindowWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	id uint64,
	reason string,
	now time.Time,
) (model.GovernanceWindow, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("begin cancel governance window tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	query := `select ` + governanceWindowSelectCols + governanceWindowFrom + ` where w.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "w.scope_environment_id", "w.scope_owner_id", "w.team_id"); restricted {
		// Scoped non-admin callers cannot cancel global windows (hidden or forbidden).
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update of w"

	cur, err := scanGovernanceWindowJoined(tx.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.GovernanceWindow{}, service.ErrGovernanceWindowNotFound
		}
		return model.GovernanceWindow{}, fmt.Errorf("lock governance window: %w", err)
	}

	isGlobal := cur.IsGlobal()
	isProd := cur.EnvironmentTier != nil && *cur.EnvironmentTier == model.EnvironmentTierProduction
	if isGlobal && actor.Role != "admin" {
		return model.GovernanceWindow{}, service.ErrQueryCredentialForbidden
	}
	if cur.WindowKind == model.GovernanceWindowKindChangeFreeze && (isGlobal || isProd) && actor.Role != "admin" {
		return model.GovernanceWindow{}, service.ErrQueryCredentialForbidden
	}
	if isGlobal || isProd {
		if err := service.RequireMFAForProductionTier(ctx, cur.EnvironmentTier); err != nil {
			return model.GovernanceWindow{}, err
		}
	}
	if cur.CancelledAt != nil {
		return model.GovernanceWindow{}, service.ErrGovernanceWindowAlreadyCancelled
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update governance_windows
		set cancelled_by_user_id = ?, cancelled_at = ?, updated_at = ?
		where id = ?
	`, actor.ID, nowUTC, nowUTC, cur.ID); err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("cancel governance window: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "governanceWindow.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "governanceWindow.windowKind", Operation: model.AuditChangeUpdate, After: cur.WindowKind},
		{Field: "governanceWindow.cancelledAt", Operation: model.AuditChangeAdd, After: nowUTC.Format(time.RFC3339)},
	}
	if reason != "" {
		changes = append(changes, model.AuditChange{Field: "governanceWindow.cancelReason", Operation: model.AuditChangeAdd, After: reason})
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, cur.ResourceID, "governance_window.cancelled", changes); err != nil {
		return model.GovernanceWindow{}, err
	}

	actorID := actor.ID
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:        model.WebhookEventGovernanceWindowCancelled,
		OccurredAt:       nowUTC,
		ActorUserID:      &actorID,
		TargetResourceID: cur.ResourceID,
		EntityType:       "governance_window",
		EntityID:         cur.ID,
		Title:            cur.Name,
		WindowKind:       cur.WindowKind,
		Status:           "cancelled",
		ConsolePath:      fmt.Sprintf("/governance-windows/%d", cur.ID),
	})
	if err != nil {
		return model.GovernanceWindow{}, err
	}
	dedupeKey := fmt.Sprintf("governance_window:%d:cancelled", cur.ID)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "governance_window", model.WebhookEventGovernanceWindowCancelled, cur.ID, 2, dedupeKey, cur.TeamID, payloadJSON); err != nil {
		return model.GovernanceWindow{}, err
	}

	updated, err := loadGovernanceWindowTx(ctx, tx, cur.ID)
	if err != nil {
		return model.GovernanceWindow{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GovernanceWindow{}, fmt.Errorf("commit cancel governance window tx: %w", err)
	}
	return updated, nil
}

func loadGovernanceWindowTx(ctx context.Context, q sqlQuerier, id uint64) (model.GovernanceWindow, error) {
	return scanGovernanceWindowJoined(q.QueryRowContext(ctx, `select `+governanceWindowSelectCols+governanceWindowFrom+` where w.id = ?`, id))
}

func scanGovernanceWindowBase(s alertRowScanner) (model.GovernanceWindow, error) {
	var w model.GovernanceWindow
	var suppressInt, blockInt, overrideInt int
	var envID, ownerID, teamID, resID, cancelBy sql.Null[uint64]
	var cancelAt sql.NullTime
	if err := s.Scan(
		&w.ID, &w.WindowKind, &w.Name, &w.Reason, &suppressInt, &blockInt, &overrideInt,
		&envID, &ownerID, &teamID, &resID,
		&w.StartsAt, &w.EndsAt, &w.CreatedByUserID, &cancelBy, &cancelAt,
		&w.CreatedAt, &w.UpdatedAt,
	); err != nil {
		return model.GovernanceWindow{}, err
	}
	w.SuppressAlerts = suppressInt != 0
	w.BlockChanges = blockInt != 0
	w.AllowEmergencyOverride = overrideInt != 0
	w.ScopeEnvironmentID = nullUint64ToPtr(envID)
	w.ScopeOwnerID = nullUint64ToPtr(ownerID)
	w.TeamID = nullUint64ToPtr(teamID)
	w.ResourceID = nullUint64ToPtr(resID)
	w.CancelledByUserID = nullUint64ToPtr(cancelBy)
	w.CancelledAt = nullTimeToPtr(cancelAt)
	w.StartsAt = w.StartsAt.UTC()
	w.EndsAt = w.EndsAt.UTC()
	w.CreatedAt = w.CreatedAt.UTC()
	w.UpdatedAt = w.UpdatedAt.UTC()
	return w, nil
}

func scanGovernanceWindowJoined(s alertRowScanner) (model.GovernanceWindow, error) {
	var w model.GovernanceWindow
	var suppressInt, blockInt, overrideInt int
	var envID, ownerID, teamID, resID, cancelBy sql.Null[uint64]
	var cancelAt sql.NullTime
	var envName, envTier, teamName sql.NullString
	if err := s.Scan(
		&w.ID, &w.WindowKind, &w.Name, &w.Reason, &suppressInt, &blockInt, &overrideInt,
		&envID, &ownerID, &teamID, &resID,
		&w.StartsAt, &w.EndsAt, &w.CreatedByUserID, &cancelBy, &cancelAt,
		&w.CreatedAt, &w.UpdatedAt, &envName, &envTier, &teamName,
	); err != nil {
		return model.GovernanceWindow{}, err
	}
	w.SuppressAlerts = suppressInt != 0
	w.BlockChanges = blockInt != 0
	w.AllowEmergencyOverride = overrideInt != 0
	w.ScopeEnvironmentID = nullUint64ToPtr(envID)
	w.ScopeOwnerID = nullUint64ToPtr(ownerID)
	w.TeamID = nullUint64ToPtr(teamID)
	w.ResourceID = nullUint64ToPtr(resID)
	w.CancelledByUserID = nullUint64ToPtr(cancelBy)
	w.CancelledAt = nullTimeToPtr(cancelAt)
	w.EnvironmentName = nullStringToPtr(envName)
	w.EnvironmentTier = nullStringToPtr(envTier)
	w.TeamName = nullStringToPtr(teamName)
	w.StartsAt = w.StartsAt.UTC()
	w.EndsAt = w.EndsAt.UTC()
	w.CreatedAt = w.CreatedAt.UTC()
	w.UpdatedAt = w.UpdatedAt.UTC()
	return w, nil
}

func boolToTinyInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
