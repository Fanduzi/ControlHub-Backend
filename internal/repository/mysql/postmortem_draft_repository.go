package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// PostmortemDraftRepository manages private per-owner incident postmortem drafts
// and human-only atomic promotion into shared incidents.postmortem_* (ADR-3 / [W1-P0-5]).
type PostmortemDraftRepository struct {
	db *sql.DB
}

// NewPostmortemDraftRepository constructs a MySQL-backed PostmortemDraftRepository.
func NewPostmortemDraftRepository(db *sql.DB) *PostmortemDraftRepository {
	return &PostmortemDraftRepository{db: db}
}

const postmortemDraftSelectCols = `
	d.id, d.incident_id, d.owner_user_id, d.summary, d.root_cause, d.action_items,
	d.evidence_json, d.actor_machine_principal_id, d.status, d.promoted_at,
	d.created_at, d.updated_at
`

func scanPostmortemDraft(s interface{ Scan(dest ...any) error }) (model.PostmortemDraft, error) {
	var (
		d          model.PostmortemDraft
		evidence   sql.NullString
		machineID  sql.Null[uint64]
		promotedAt sql.NullTime
	)
	if err := s.Scan(
		&d.ID, &d.IncidentID, &d.OwnerUserID, &d.Summary, &d.RootCause, &d.ActionItems,
		&evidence, &machineID, &d.Status, &promotedAt, &d.CreatedAt, &d.UpdatedAt,
	); err != nil {
		return model.PostmortemDraft{}, err
	}
	if evidence.Valid && evidence.String != "" {
		d.Evidence = json.RawMessage(evidence.String)
	}
	d.ActorMachinePrincipalID = nullUint64ToPtr(machineID)
	if promotedAt.Valid {
		t := promotedAt.Time.UTC()
		d.PromotedAt = &t
	}
	d.CreatedAt = d.CreatedAt.UTC()
	d.UpdatedAt = d.UpdatedAt.UTC()
	return d, nil
}

type scopedIncidentDraftTarget struct {
	ID          uint64
	IncidentKey string
	ResourceID  *uint64
	EnvTier     *string
}

func loadScopedIncidentDraftTarget(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, incidentID uint64, forUpdate bool) (scopedIncidentDraftTarget, error) {
	query := `
		select i.id, i.incident_key, i.resource_id, e.tier
		from incidents i
		left join environments e on e.id = i.scope_environment_id
		where i.id = ?
	`
	args := []any{incidentID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	if forUpdate {
		query += " for update of i"
	}

	var (
		st      scopedIncidentDraftTarget
		resID   sql.Null[uint64]
		envTier sql.NullString
	)
	if err := q.QueryRowContext(ctx, query, args...).Scan(&st.ID, &st.IncidentKey, &resID, &envTier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return scopedIncidentDraftTarget{}, service.ErrIncidentNotFound
		}
		return scopedIncidentDraftTarget{}, fmt.Errorf("load incident for postmortem draft: %w", err)
	}
	st.ResourceID = nullUint64ToPtr(resID)
	st.EnvTier = nullStringToPtr(envTier)
	return st, nil
}

func (r *PostmortemDraftRepository) GetPostmortemDraft(ctx context.Context, ownerUserID, incidentID uint64) (model.PostmortemDraft, error) {
	target, err := loadScopedIncidentDraftTarget(ctx, r.db, incidentID, false)
	if err != nil {
		return model.PostmortemDraft{}, err
	}
	if err := service.RequirePersonalMFAForProductionTier(ctx, target.EnvTier); err != nil {
		return model.PostmortemDraft{}, err
	}
	draft, err := scanPostmortemDraft(r.db.QueryRowContext(ctx, `
		select `+postmortemDraftSelectCols+`
		from incident_postmortem_drafts d
		where d.incident_id = ? and d.owner_user_id = ?
	`, target.ID, ownerUserID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.PostmortemDraft{}, service.ErrPostmortemDraftNotFound
		}
		return model.PostmortemDraft{}, fmt.Errorf("get postmortem draft: %w", err)
	}
	return draft, nil
}

func (r *PostmortemDraftRepository) UpsertPostmortemDraftWithAudit(
	ctx context.Context,
	ownerUserID uint64,
	machinePrincipalID *uint64,
	incidentID uint64,
	summary, rootCause, actionItems string,
	evidenceJSON *string,
	now time.Time,
) (model.PostmortemDraft, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.PostmortemDraft{}, fmt.Errorf("begin upsert postmortem draft tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	target, err := loadScopedIncidentDraftTarget(ctx, tx, incidentID, false)
	if err != nil {
		return model.PostmortemDraft{}, err
	}
	if err := service.RequirePersonalMFAForProductionTier(ctx, target.EnvTier); err != nil {
		return model.PostmortemDraft{}, err
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		insert into incident_postmortem_drafts (
			incident_id, owner_user_id, summary, root_cause, action_items,
			evidence_json, actor_machine_principal_id, status, promoted_at, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, 'draft', null, ?, ?)
		on duplicate key update
			summary = values(summary),
			root_cause = values(root_cause),
			action_items = values(action_items),
			evidence_json = values(evidence_json),
			actor_machine_principal_id = values(actor_machine_principal_id),
			status = 'draft',
			promoted_at = null,
			updated_at = values(updated_at)
	`, target.ID, ownerUserID, summary, rootCause, actionItems,
		nullableStringPtr(evidenceJSON), nullableUint64Ptr(machinePrincipalID), nowUTC, nowUTC); err != nil {
		return model.PostmortemDraft{}, fmt.Errorf("upsert postmortem draft: %w", err)
	}

	draft, err := scanPostmortemDraft(tx.QueryRowContext(ctx, `
		select `+postmortemDraftSelectCols+`
		from incident_postmortem_drafts d
		where d.incident_id = ? and d.owner_user_id = ?
	`, target.ID, ownerUserID))
	if err != nil {
		return model.PostmortemDraft{}, fmt.Errorf("load saved postmortem draft: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: target.ID},
		{Field: "incident.incidentKey", Operation: model.AuditChangeUpdate, After: target.IncidentKey},
		{Field: "postmortemDraft.id", Operation: model.AuditChangeUpdate, After: draft.ID},
		{Field: "postmortemDraft.ownerUserId", Operation: model.AuditChangeUpdate, After: ownerUserID},
	}
	if err := insertPostmortemDraftAuditTx(ctx, tx, ownerUserID, machinePrincipalID, target.ResourceID, "incident.postmortem_draft.saved", changes); err != nil {
		return model.PostmortemDraft{}, err
	}

	if err := tx.Commit(); err != nil {
		return model.PostmortemDraft{}, fmt.Errorf("commit upsert postmortem draft tx: %w", err)
	}
	return draft, nil
}

func (r *PostmortemDraftRepository) DeletePostmortemDraftWithAudit(
	ctx context.Context,
	ownerUserID uint64,
	machinePrincipalID *uint64,
	incidentID uint64,
	now time.Time,
) error {
	_ = now
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete postmortem draft tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	target, err := loadScopedIncidentDraftTarget(ctx, tx, incidentID, false)
	if err != nil {
		return err
	}
	if err := service.RequirePersonalMFAForProductionTier(ctx, target.EnvTier); err != nil {
		return err
	}

	var draftID uint64
	if err := tx.QueryRowContext(ctx, `
		select id from incident_postmortem_drafts
		where incident_id = ? and owner_user_id = ?
		for update
	`, target.ID, ownerUserID).Scan(&draftID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrPostmortemDraftNotFound
		}
		return fmt.Errorf("lock postmortem draft for delete: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		delete from incident_postmortem_drafts
		where id = ? and owner_user_id = ?
	`, draftID, ownerUserID); err != nil {
		return fmt.Errorf("delete postmortem draft: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeRemove, Before: target.ID},
		{Field: "incident.incidentKey", Operation: model.AuditChangeRemove, Before: target.IncidentKey},
		{Field: "postmortemDraft.id", Operation: model.AuditChangeRemove, Before: draftID},
		{Field: "postmortemDraft.ownerUserId", Operation: model.AuditChangeRemove, Before: ownerUserID},
	}
	if err := insertPostmortemDraftAuditTx(ctx, tx, ownerUserID, machinePrincipalID, target.ResourceID, "incident.postmortem_draft.discarded", changes); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete postmortem draft tx: %w", err)
	}
	return nil
}

// PromotePostmortemDraftWithAudit atomically copies the human owner's private
// draft into incidents.postmortem_*, marks the draft promoted, writes a timeline
// entry, and attributes audit strictly to the human actor_user_id (ADR-3).
func (r *PostmortemDraftRepository) PromotePostmortemDraftWithAudit(
	ctx context.Context,
	actorUserID uint64,
	incidentID uint64,
	now time.Time,
) (model.PostmortemDraftPromoteResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.PostmortemDraftPromoteResponse{}, fmt.Errorf("begin promote postmortem draft tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	target, err := loadScopedIncidentDraftTarget(ctx, tx, incidentID, true)
	if err != nil {
		return model.PostmortemDraftPromoteResponse{}, err
	}
	if err := service.RequireMFAForProductionTier(ctx, target.EnvTier); err != nil {
		return model.PostmortemDraftPromoteResponse{}, err
	}

	draft, err := scanPostmortemDraft(tx.QueryRowContext(ctx, `
		select `+postmortemDraftSelectCols+`
		from incident_postmortem_drafts d
		where d.incident_id = ? and d.owner_user_id = ?
		for update
	`, target.ID, actorUserID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.PostmortemDraftPromoteResponse{}, service.ErrPostmortemDraftNotFound
		}
		return model.PostmortemDraftPromoteResponse{}, fmt.Errorf("lock postmortem draft for promote: %w", err)
	}
	if draft.Status == model.PostmortemDraftStatusPromoted {
		return model.PostmortemDraftPromoteResponse{}, service.ErrPostmortemDraftAlreadyPromoted
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update incidents
		set postmortem_summary = ?,
		    postmortem_root_cause = ?,
		    postmortem_action_items = ?,
		    postmortem_updated_at = ?,
		    version = version + 1,
		    updated_at = ?
		where id = ?
	`, draft.Summary, draft.RootCause, draft.ActionItems, nowUTC, nowUTC, target.ID); err != nil {
		return model.PostmortemDraftPromoteResponse{}, fmt.Errorf("apply promoted postmortem to incident: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		update incident_postmortem_drafts
		set status = 'promoted', promoted_at = ?, updated_at = ?
		where id = ? and owner_user_id = ?
	`, nowUTC, nowUTC, draft.ID, actorUserID); err != nil {
		return model.PostmortemDraftPromoteResponse{}, fmt.Errorf("mark postmortem draft promoted: %w", err)
	}

	metaJSON, _ := json.Marshal(map[string]any{"draftId": draft.ID, "promotedFromPersonalDraft": true})
	actorPtr := &actorUserID
	if err := insertIncidentTimelineTx(ctx, tx, target.ID, model.IncidentTimelinePostmortemUpdated, actorPtr, "Postmortem promoted from personal draft", string(metaJSON), nowUTC); err != nil {
		return model.PostmortemDraftPromoteResponse{}, err
	}

	changes := []model.AuditChange{
		{Field: "incident.id", Operation: model.AuditChangeUpdate, After: target.ID},
		{Field: "incident.incidentKey", Operation: model.AuditChangeUpdate, After: target.IncidentKey},
		{Field: "postmortemDraft.id", Operation: model.AuditChangeUpdate, After: draft.ID},
		{Field: "incident.postmortemPromoted", Operation: model.AuditChangeUpdate, After: true},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, target.ResourceID, "incident.postmortem_draft.promoted", changes); err != nil {
		return model.PostmortemDraftPromoteResponse{}, err
	}

	updatedInc, err := loadIncidentTx(ctx, tx, target.ID)
	if err != nil {
		return model.PostmortemDraftPromoteResponse{}, err
	}
	updatedDraft, err := scanPostmortemDraft(tx.QueryRowContext(ctx, `
		select `+postmortemDraftSelectCols+`
		from incident_postmortem_drafts d
		where d.id = ?
	`, draft.ID))
	if err != nil {
		return model.PostmortemDraftPromoteResponse{}, fmt.Errorf("reload promoted postmortem draft: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return model.PostmortemDraftPromoteResponse{}, fmt.Errorf("commit promote postmortem draft tx: %w", err)
	}
	return model.PostmortemDraftPromoteResponse{
		Incident: updatedInc,
		Draft:    updatedDraft,
	}, nil
}

func insertPostmortemDraftAuditTx(
	ctx context.Context,
	tx *sql.Tx,
	ownerUserID uint64,
	machinePrincipalID *uint64,
	targetResourceID *uint64,
	eventType string,
	changes []model.AuditChange,
) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal %s audit changes: %w", eventType, err)
		}
		encoded = string(raw)
	}
	var actorUserArg, actorMachineArg any
	if machinePrincipalID != nil && *machinePrincipalID > 0 {
		actorUserArg = nil
		actorMachineArg = *machinePrincipalID
	} else {
		actorUserArg = nullableActorID(ownerUserID)
		actorMachineArg = nil
	}
	_, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, ?, ?, ?, 'succeeded', ?, utc_timestamp())
	`, actorUserArg, actorMachineArg, nullableUint64Ptr(targetResourceID), eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", eventType, err)
	}
	return nil
}

var _ service.PostmortemDraftRepository = (*PostmortemDraftRepository)(nil)
