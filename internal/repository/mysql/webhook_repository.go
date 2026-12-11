package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
)

const maxRetainedDeliveriesPerWebhook = 200

// WebhookRepository persists governed outbound webhooks and atomic mutation audits.
type WebhookRepository struct {
	db *sql.DB
}

// NewWebhookRepository constructs a MySQL-backed WebhookRepository.
func NewWebhookRepository(db *sql.DB) *WebhookRepository {
	return &WebhookRepository{db: db}
}

func (r *WebhookRepository) ListWebhooks(ctx context.Context) ([]model.GovernanceWebhook, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, name, url, event_types, payload_format, is_active, team_id, created_by_user_id,
		       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
		from governance_webhooks
		order by id desc
	`)
	if err != nil {
		return nil, fmt.Errorf("list governance webhooks: %w", err)
	}
	defer rows.Close()

	items := make([]model.GovernanceWebhook, 0)
	for rows.Next() {
		item, err := scanGovernanceWebhook(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *WebhookRepository) GetWebhookByID(ctx context.Context, id uint64) (*model.GovernanceWebhookRecord, error) {
	row := r.db.QueryRowContext(ctx, `
		select id, name, url, coalesce(url_ciphertext, ''), signing_secret_ciphertext, event_types, payload_format, is_active, team_id, created_by_user_id,
		       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
		from governance_webhooks
		where id = ?
	`, id)
	rec, err := scanGovernanceWebhookRecord(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrWebhookNotFound
		}
		return nil, err
	}
	return &rec, nil
}

func (r *WebhookRepository) ListActiveByEventType(ctx context.Context, eventType string) ([]model.GovernanceWebhookRecord, error) {
	return r.ListActiveByEventTypeAndTeam(ctx, eventType, nil)
}

// ListActiveByEventTypeAndTeam resolves active webhooks subscribed to eventType
// under ADR-3 team-scoped routing:
//   - teamID != nil: matches webhooks with team_id = ? OR admin-explicit global (team_id IS NULL)
//   - teamID == nil: matches global (team_id IS NULL) webhooks only
func (r *WebhookRepository) ListActiveByEventTypeAndTeam(ctx context.Context, eventType string, teamID *uint64) ([]model.GovernanceWebhookRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if teamID != nil && *teamID > 0 {
		rows, err = r.db.QueryContext(ctx, `
			select id, name, url, coalesce(url_ciphertext, ''), signing_secret_ciphertext, event_types, payload_format, is_active, team_id, created_by_user_id,
			       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
			from governance_webhooks
			where is_active = 1 and (team_id is null or team_id = ?)
			order by id asc
		`, *teamID)
	} else {
		rows, err = r.db.QueryContext(ctx, `
			select id, name, url, coalesce(url_ciphertext, ''), signing_secret_ciphertext, event_types, payload_format, is_active, team_id, created_by_user_id,
			       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
			from governance_webhooks
			where is_active = 1 and team_id is null
			order by id asc
		`)
	}
	if err != nil {
		return nil, fmt.Errorf("list active governance webhooks: %w", err)
	}
	defer rows.Close()

	out := make([]model.GovernanceWebhookRecord, 0)
	for rows.Next() {
		rec, err := scanGovernanceWebhookRecord(rows)
		if err != nil {
			return nil, err
		}
		if slices.Contains(rec.EventTypes, eventType) {
			out = append(out, rec)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetActiveByIDForTeam resolves a specific active governance webhook only when
// it is either global (team_id IS NULL) or scoped to teamID (ADR-3).
func (r *WebhookRepository) GetActiveByIDForTeam(ctx context.Context, webhookID uint64, teamID *uint64) (*model.GovernanceWebhookRecord, error) {
	if webhookID == 0 {
		return nil, nil
	}
	var row *sql.Row
	if teamID != nil && *teamID > 0 {
		row = r.db.QueryRowContext(ctx, `
			select id, name, url, coalesce(url_ciphertext, ''), signing_secret_ciphertext, event_types, payload_format, is_active, team_id, created_by_user_id,
			       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
			from governance_webhooks
			where id = ? and is_active = 1 and (team_id is null or team_id = ?)
		`, webhookID, *teamID)
	} else {
		row = r.db.QueryRowContext(ctx, `
			select id, name, url, coalesce(url_ciphertext, ''), signing_secret_ciphertext, event_types, payload_format, is_active, team_id, created_by_user_id,
			       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
			from governance_webhooks
			where id = ? and is_active = 1 and team_id is null
		`, webhookID)
	}
	rec, err := scanGovernanceWebhookRecord(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &rec, nil
}

func (r *WebhookRepository) CreateWebhookWithAudit(
	ctx context.Context,
	actorUserID uint64,
	name, redactedURL string,
	sealFn service.WebhookCreateSealFunc,
	eventTypes []string,
	payloadFormat string,
	isActive bool,
	teamID *uint64,
	changes []model.AuditChange,
) (model.GovernanceWebhook, error) {
	if sealFn == nil {
		return model.GovernanceWebhook{}, errors.New("webhook seal function is required")
	}
	eventsJSON, err := json.Marshal(eventTypes)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("marshal webhook event_types: %w", err)
	}
	if !model.IsSupportedGovernanceWebhookPayloadFormat(payloadFormat) {
		payloadFormat = model.WebhookPayloadFormatControlHub
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("begin create webhook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var teamArg any
	if teamID != nil && *teamID > 0 {
		ok, err := rowExistsByID(ctx, tx, `select 1 from teams where id = ? and archived_at is null`, *teamID)
		if err != nil {
			return model.GovernanceWebhook{}, err
		}
		if !ok {
			return model.GovernanceWebhook{}, service.ErrTeamNotFound
		}
		teamArg = *teamID
	}

	res, err := tx.ExecContext(ctx, `
		insert into governance_webhooks (name, url, url_ciphertext, signing_secret_ciphertext, event_types, payload_format, is_active, team_id, created_by_user_id)
		values (?, ?, null, '', ?, ?, ?, ?, ?)
	`, name, redactedURL, string(eventsJSON), payloadFormat, isActive, teamArg, actorUserID)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("insert governance webhook: %w", err)
	}
	insertedID, err := res.LastInsertId()
	if err != nil || insertedID <= 0 {
		return model.GovernanceWebhook{}, fmt.Errorf("last insert webhook id: %w", err)
	}
	webhookID := uint64(insertedID)
	urlCiphertext, signingSecretCiphertext, err := sealFn(webhookID)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	var urlCipherArg any
	if urlCiphertext != "" {
		urlCipherArg = urlCiphertext
	}
	if _, err := tx.ExecContext(ctx, `
		update governance_webhooks
		set url_ciphertext = ?, signing_secret_ciphertext = ?
		where id = ?
	`, urlCipherArg, signingSecretCiphertext, webhookID); err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("seal governance webhook %d: %w", webhookID, err)
	}

	auditChanges := append([]model.AuditChange{
		{Field: "webhookId", Operation: model.AuditChangeAdd, After: webhookID},
	}, changes...)
	if err := insertWebhookAuditTx(ctx, tx, actorUserID, "webhook.created", auditChanges); err != nil {
		return model.GovernanceWebhook{}, err
	}

	row := tx.QueryRowContext(ctx, `
		select id, name, url, event_types, payload_format, is_active, team_id, created_by_user_id,
		       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
		from governance_webhooks
		where id = ?
	`, insertedID)
	created, err := scanGovernanceWebhook(row)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("commit create webhook tx: %w", err)
	}
	return created, nil
}

func (r *WebhookRepository) UpdateWebhookWithAudit(
	ctx context.Context,
	actorUserID uint64,
	id uint64,
	patch service.WebhookUpdatePatch,
	changes []model.AuditChange,
) (model.GovernanceWebhook, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("begin update webhook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentName, currentURL, currentCiphertext, currentEventsRaw, currentPayloadFormat string
	var currentURLCiphertext sql.NullString
	var currentTeamID sql.Null[uint64]
	var currentActive bool
	err = tx.QueryRowContext(ctx, `
		select name, url, url_ciphertext, signing_secret_ciphertext, event_types, payload_format, is_active, team_id
		from governance_webhooks
		where id = ?
		for update
	`, id).Scan(&currentName, &currentURL, &currentURLCiphertext, &currentCiphertext, &currentEventsRaw, &currentPayloadFormat, &currentActive, &currentTeamID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.GovernanceWebhook{}, service.ErrWebhookNotFound
		}
		return model.GovernanceWebhook{}, fmt.Errorf("lock governance webhook: %w", err)
	}

	if patch.Name != nil {
		currentName = *patch.Name
	}
	if patch.URL != nil {
		currentURL = *patch.URL
	}
	if patch.URLCiphertext != nil {
		currentURLCiphertext = sql.NullString{String: *patch.URLCiphertext, Valid: *patch.URLCiphertext != ""}
	}
	if patch.SigningSecretCiphertext != nil {
		currentCiphertext = *patch.SigningSecretCiphertext
	}
	if patch.EventTypes != nil {
		raw, err := json.Marshal(*patch.EventTypes)
		if err != nil {
			return model.GovernanceWebhook{}, fmt.Errorf("marshal updated webhook event_types: %w", err)
		}
		currentEventsRaw = string(raw)
	}
	if patch.PayloadFormat != nil {
		currentPayloadFormat = *patch.PayloadFormat
	}
	if patch.IsActive != nil {
		currentActive = *patch.IsActive
	}
	var teamArg any
	if currentTeamID.Valid {
		teamArg = currentTeamID.V
	}
	if patch.TeamIDSet {
		if patch.TeamID == nil {
			teamArg = nil
		} else {
			ok, err := rowExistsByID(ctx, tx, `select 1 from teams where id = ? and archived_at is null`, *patch.TeamID)
			if err != nil {
				return model.GovernanceWebhook{}, err
			}
			if !ok {
				return model.GovernanceWebhook{}, service.ErrTeamNotFound
			}
			teamArg = *patch.TeamID
		}
	}

	if _, err := tx.ExecContext(ctx, `
		update governance_webhooks
		set name = ?, url = ?, url_ciphertext = ?, signing_secret_ciphertext = ?, event_types = ?, payload_format = ?, is_active = ?, team_id = ?
		where id = ?
	`, currentName, currentURL, currentURLCiphertext, currentCiphertext, currentEventsRaw, currentPayloadFormat, currentActive, teamArg, id); err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("update governance webhook: %w", err)
	}

	auditChanges := append([]model.AuditChange{
		{Field: "webhookId", Operation: model.AuditChangeUpdate, After: id},
	}, changes...)
	if err := insertWebhookAuditTx(ctx, tx, actorUserID, "webhook.updated", auditChanges); err != nil {
		return model.GovernanceWebhook{}, err
	}

	row := tx.QueryRowContext(ctx, `
		select id, name, url, event_types, payload_format, is_active, team_id, created_by_user_id,
		       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
		from governance_webhooks
		where id = ?
	`, id)
	updated, err := scanGovernanceWebhook(row)
	if err != nil {
		return model.GovernanceWebhook{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("commit update webhook tx: %w", err)
	}
	return updated, nil
}

func (r *WebhookRepository) DeleteWebhookWithAudit(
	ctx context.Context,
	actorUserID uint64,
	id uint64,
	changes []model.AuditChange,
) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete webhook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `delete from governance_webhooks where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete governance webhook: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete governance webhook rows affected: %w", err)
	}
	if affected == 0 {
		return service.ErrWebhookNotFound
	}
	if _, err := tx.ExecContext(ctx, `delete from governance_webhook_deliveries where webhook_id = ?`, id); err != nil {
		return fmt.Errorf("delete governance webhook deliveries: %w", err)
	}

	auditChanges := append([]model.AuditChange{
		{Field: "webhookId", Operation: model.AuditChangeRemove, Before: id},
	}, changes...)
	if err := insertWebhookAuditTx(ctx, tx, actorUserID, "webhook.deleted", auditChanges); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete webhook tx: %w", err)
	}
	return nil
}

func (r *WebhookRepository) UpdateDeliveryStatus(ctx context.Context, id uint64, deliveredAt time.Time, status string, httpCode *int) error {
	var codeArg any
	if httpCode != nil {
		codeArg = *httpCode
	}
	_, err := r.db.ExecContext(ctx, `
		update governance_webhooks
		set last_delivery_at = ?, last_delivery_status = ?, last_delivery_code = ?
		where id = ?
	`, deliveredAt.UTC(), status, codeArg, id)
	return err
}

func (r *WebhookRepository) RecordDelivery(ctx context.Context, rec webhook.DeliveryRecordInput) (model.GovernanceWebhookDelivery, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("begin record delivery tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	created, err := insertDeliveryTx(ctx, tx, rec)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	if err := pruneOldDeliveriesTx(ctx, tx, rec.WebhookID); err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("commit record delivery tx: %w", err)
	}
	return created, nil
}

func (r *WebhookRepository) RecordReplayDeliveryWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec webhook.DeliveryRecordInput,
	changes []model.AuditChange,
) (model.GovernanceWebhookDelivery, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("begin replay delivery tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	created, err := insertDeliveryTx(ctx, tx, rec)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	if err := pruneOldDeliveriesTx(ctx, tx, rec.WebhookID); err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}

	var codeArg any
	if rec.HTTPStatus != nil {
		codeArg = *rec.HTTPStatus
	}
	if _, err := tx.ExecContext(ctx, `
		update governance_webhooks
		set last_delivery_at = ?, last_delivery_status = ?, last_delivery_code = ?
		where id = ?
	`, rec.CompletedAt.UTC(), rec.Status, codeArg, rec.WebhookID); err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("update webhook last delivery after replay: %w", err)
	}

	if err := insertWebhookAuditTx(ctx, tx, actorUserID, "webhook.delivery_replayed", changes); err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("commit replay delivery tx: %w", err)
	}
	return created, nil
}

func (r *WebhookRepository) ListDeliveries(ctx context.Context, webhookID uint64, limit int) ([]model.GovernanceWebhookDelivery, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, webhook_id, delivery_uuid, event_type, payload_format, status,
		       http_status, attempts, error_summary, payload_json, replayed_from_id, outbox_event_id,
		       created_at, completed_at
		from governance_webhook_deliveries
		where webhook_id = ?
		order by id desc
		limit ?
	`, webhookID, limit)
	if err != nil {
		return nil, fmt.Errorf("list governance webhook deliveries: %w", err)
	}
	defer rows.Close()

	items := make([]model.GovernanceWebhookDelivery, 0)
	for rows.Next() {
		item, err := scanGovernanceWebhookDelivery(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (r *WebhookRepository) GetDeliveryByID(ctx context.Context, webhookID, deliveryID uint64) (*model.GovernanceWebhookDelivery, error) {
	row := r.db.QueryRowContext(ctx, `
		select id, webhook_id, delivery_uuid, event_type, payload_format, status,
		       http_status, attempts, error_summary, payload_json, replayed_from_id, outbox_event_id,
		       created_at, completed_at
		from governance_webhook_deliveries
		where webhook_id = ? and id = ?
	`, webhookID, deliveryID)
	item, err := scanGovernanceWebhookDelivery(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrWebhookDeliveryNotFound
		}
		return nil, err
	}
	return &item, nil
}

func insertDeliveryTx(ctx context.Context, tx *sql.Tx, rec webhook.DeliveryRecordInput) (model.GovernanceWebhookDelivery, error) {
	var httpStatusArg any
	if rec.HTTPStatus != nil {
		httpStatusArg = *rec.HTTPStatus
	}
	var replayedFromArg any
	if rec.ReplayedFromID != nil {
		replayedFromArg = *rec.ReplayedFromID
	}
	var outboxEventArg any
	if rec.OutboxEventID != nil && *rec.OutboxEventID > 0 {
		outboxEventArg = *rec.OutboxEventID
	}
	createdAt := rec.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	completedAt := rec.CompletedAt.UTC()
	if completedAt.IsZero() {
		completedAt = createdAt
	}
	attempts := rec.Attempts
	if attempts < 1 {
		attempts = 1
	}
	format := rec.PayloadFormat
	if !model.IsSupportedGovernanceWebhookPayloadFormat(format) {
		format = model.WebhookPayloadFormatControlHub
	}

	res, err := tx.ExecContext(ctx, `
		insert into governance_webhook_deliveries (
			webhook_id, delivery_uuid, event_type, payload_format, status,
			http_status, attempts, error_summary, payload_json, replayed_from_id, outbox_event_id,
			created_at, completed_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		on duplicate key update
			status = values(status),
			http_status = values(http_status),
			attempts = attempts + 1,
			error_summary = values(error_summary),
			payload_json = values(payload_json),
			completed_at = values(completed_at),
			id = last_insert_id(id)
	`, rec.WebhookID, rec.DeliveryUUID, rec.EventType, format, rec.Status,
		httpStatusArg, attempts, rec.ErrorSummary, rec.PayloadJSON, replayedFromArg, outboxEventArg,
		createdAt, completedAt)
	if err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("insert governance webhook delivery: %w", err)
	}
	insertedID, err := res.LastInsertId()
	if err != nil {
		return model.GovernanceWebhookDelivery{}, fmt.Errorf("last insert webhook delivery id: %w", err)
	}

	row := tx.QueryRowContext(ctx, `
		select id, webhook_id, delivery_uuid, event_type, payload_format, status,
		       http_status, attempts, error_summary, payload_json, replayed_from_id, outbox_event_id,
		       created_at, completed_at
		from governance_webhook_deliveries
		where id = ?
	`, insertedID)
	return scanGovernanceWebhookDelivery(row)
}

func pruneOldDeliveriesTx(ctx context.Context, tx *sql.Tx, webhookID uint64) error {
	var cutoffID uint64
	err := tx.QueryRowContext(ctx, `
		select id
		from governance_webhook_deliveries
		where webhook_id = ?
		order by id desc
		limit 1 offset ?
	`, webhookID, maxRetainedDeliveriesPerWebhook-1).Scan(&cutoffID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find delivery retention cutoff: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		delete from governance_webhook_deliveries
		where webhook_id = ? and id < ?
	`, webhookID, cutoffID); err != nil {
		return fmt.Errorf("prune old governance webhook deliveries: %w", err)
	}
	return nil
}

func scanGovernanceWebhookDelivery(s webhookRowScanner) (model.GovernanceWebhookDelivery, error) {
	var item model.GovernanceWebhookDelivery
	var httpStatus sql.NullInt64
	var replayedFrom sql.NullInt64
	var outboxEventID sql.Null[uint64]
	if err := s.Scan(
		&item.ID,
		&item.WebhookID,
		&item.DeliveryUUID,
		&item.EventType,
		&item.PayloadFormat,
		&item.Status,
		&httpStatus,
		&item.Attempts,
		&item.ErrorSummary,
		&item.PayloadJSON,
		&replayedFrom,
		&outboxEventID,
		&item.CreatedAt,
		&item.CompletedAt,
	); err != nil {
		return model.GovernanceWebhookDelivery{}, err
	}
	if httpStatus.Valid {
		code := int(httpStatus.Int64)
		item.HTTPStatus = &code
	}
	if replayedFrom.Valid {
		id := uint64(replayedFrom.Int64)
		item.ReplayedFromID = &id
	}
	if outboxEventID.Valid {
		v := outboxEventID.V
		item.OutboxEventID = &v
	}
	item.CreatedAt = item.CreatedAt.UTC()
	item.CompletedAt = item.CompletedAt.UTC()
	return item, nil
}

func insertWebhookAuditTx(ctx context.Context, tx *sql.Tx, actorUserID uint64, eventType string, changes []model.AuditChange) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal webhook audit changes: %w", err)
		}
		encoded = string(raw)
	}
	_, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, null, ?, 'succeeded', ?, utc_timestamp())
	`, actorUserID, eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", eventType, err)
	}
	return nil
}

type webhookRowScanner interface {
	Scan(dest ...any) error
}

func scanGovernanceWebhook(s webhookRowScanner) (model.GovernanceWebhook, error) {
	var item model.GovernanceWebhook
	var rawEvents string
	var teamID sql.Null[uint64]
	var lastDeliveryAt sql.NullTime
	var lastStatus sql.NullString
	var lastCode sql.NullInt64
	if err := s.Scan(
		&item.ID,
		&item.Name,
		&item.URL,
		&rawEvents,
		&item.PayloadFormat,
		&item.IsActive,
		&teamID,
		&item.CreatedByUserID,
		&item.CreatedAt,
		&item.UpdatedAt,
		&lastDeliveryAt,
		&lastStatus,
		&lastCode,
	); err != nil {
		return model.GovernanceWebhook{}, err
	}
	item.URL = webhook.RedactURL(item.URL)
	if !model.IsSupportedGovernanceWebhookPayloadFormat(item.PayloadFormat) {
		item.PayloadFormat = model.WebhookPayloadFormatControlHub
	}
	if err := json.Unmarshal([]byte(rawEvents), &item.EventTypes); err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("decode webhook event_types: %w", err)
	}
	if item.EventTypes == nil {
		item.EventTypes = []string{}
	}
	if teamID.Valid {
		v := teamID.V
		item.TeamID = &v
	}
	item.HasSigningSecret = true
	if lastDeliveryAt.Valid {
		t := lastDeliveryAt.Time.UTC()
		item.LastDeliveryAt = &t
	}
	if lastStatus.Valid {
		st := lastStatus.String
		item.LastDeliveryStatus = &st
	}
	if lastCode.Valid {
		code := int(lastCode.Int64)
		item.LastDeliveryCode = &code
	}
	return item, nil
}

func scanGovernanceWebhookRecord(s webhookRowScanner) (model.GovernanceWebhookRecord, error) {
	var rec model.GovernanceWebhookRecord
	var rawEvents string
	var teamID sql.Null[uint64]
	var lastDeliveryAt sql.NullTime
	var lastStatus sql.NullString
	var lastCode sql.NullInt64
	if err := s.Scan(
		&rec.ID,
		&rec.Name,
		&rec.URL,
		&rec.URLCiphertext,
		&rec.SigningSecretCiphertext,
		&rawEvents,
		&rec.PayloadFormat,
		&rec.IsActive,
		&teamID,
		&rec.CreatedByUserID,
		&rec.CreatedAt,
		&rec.UpdatedAt,
		&lastDeliveryAt,
		&lastStatus,
		&lastCode,
	); err != nil {
		return model.GovernanceWebhookRecord{}, err
	}
	if !model.IsSupportedGovernanceWebhookPayloadFormat(rec.PayloadFormat) {
		rec.PayloadFormat = model.WebhookPayloadFormatControlHub
	}
	if err := json.Unmarshal([]byte(rawEvents), &rec.EventTypes); err != nil {
		return model.GovernanceWebhookRecord{}, fmt.Errorf("decode webhook event_types: %w", err)
	}
	if rec.EventTypes == nil {
		rec.EventTypes = []string{}
	}
	if teamID.Valid {
		v := teamID.V
		rec.TeamID = &v
	}
	rec.HasSigningSecret = rec.SigningSecretCiphertext != ""
	if lastDeliveryAt.Valid {
		t := lastDeliveryAt.Time.UTC()
		rec.LastDeliveryAt = &t
	}
	if lastStatus.Valid {
		st := lastStatus.String
		rec.LastDeliveryStatus = &st
	}
	if lastCode.Valid {
		code := int(lastCode.Int64)
		rec.LastDeliveryCode = &code
	}
	return rec, nil
}
