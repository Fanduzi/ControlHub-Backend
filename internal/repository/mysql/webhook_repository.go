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
)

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
		select id, name, url, event_types, is_active, created_by_user_id,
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
		select id, name, url, signing_secret_ciphertext, event_types, is_active, created_by_user_id,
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
	rows, err := r.db.QueryContext(ctx, `
		select id, name, url, signing_secret_ciphertext, event_types, is_active, created_by_user_id,
		       created_at, updated_at, last_delivery_at, last_delivery_status, last_delivery_code
		from governance_webhooks
		where is_active = 1
		order by id asc
	`)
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

func (r *WebhookRepository) CreateWebhookWithAudit(
	ctx context.Context,
	actorUserID uint64,
	name, url, signingSecretCiphertext string,
	eventTypes []string,
	isActive bool,
	changes []model.AuditChange,
) (model.GovernanceWebhook, error) {
	eventsJSON, err := json.Marshal(eventTypes)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("marshal webhook event_types: %w", err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("begin create webhook tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		insert into governance_webhooks (name, url, signing_secret_ciphertext, event_types, is_active, created_by_user_id)
		values (?, ?, ?, ?, ?, ?)
	`, name, url, signingSecretCiphertext, string(eventsJSON), isActive, actorUserID)
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("insert governance webhook: %w", err)
	}
	insertedID, err := res.LastInsertId()
	if err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("last insert webhook id: %w", err)
	}

	auditChanges := append([]model.AuditChange{
		{Field: "webhookId", Operation: model.AuditChangeAdd, After: uint64(insertedID)},
	}, changes...)
	if err := insertWebhookAuditTx(ctx, tx, actorUserID, "webhook.created", auditChanges); err != nil {
		return model.GovernanceWebhook{}, err
	}

	row := tx.QueryRowContext(ctx, `
		select id, name, url, event_types, is_active, created_by_user_id,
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

	var currentName, currentURL, currentCiphertext, currentEventsRaw string
	var currentActive bool
	err = tx.QueryRowContext(ctx, `
		select name, url, signing_secret_ciphertext, event_types, is_active
		from governance_webhooks
		where id = ?
		for update
	`, id).Scan(&currentName, &currentURL, &currentCiphertext, &currentEventsRaw, &currentActive)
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
	if patch.IsActive != nil {
		currentActive = *patch.IsActive
	}

	if _, err := tx.ExecContext(ctx, `
		update governance_webhooks
		set name = ?, url = ?, signing_secret_ciphertext = ?, event_types = ?, is_active = ?
		where id = ?
	`, currentName, currentURL, currentCiphertext, currentEventsRaw, currentActive, id); err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("update governance webhook: %w", err)
	}

	auditChanges := append([]model.AuditChange{
		{Field: "webhookId", Operation: model.AuditChangeUpdate, After: id},
	}, changes...)
	if err := insertWebhookAuditTx(ctx, tx, actorUserID, "webhook.updated", auditChanges); err != nil {
		return model.GovernanceWebhook{}, err
	}

	row := tx.QueryRowContext(ctx, `
		select id, name, url, event_types, is_active, created_by_user_id,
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
	var lastDeliveryAt sql.NullTime
	var lastStatus sql.NullString
	var lastCode sql.NullInt64
	if err := s.Scan(
		&item.ID,
		&item.Name,
		&item.URL,
		&rawEvents,
		&item.IsActive,
		&item.CreatedByUserID,
		&item.CreatedAt,
		&item.UpdatedAt,
		&lastDeliveryAt,
		&lastStatus,
		&lastCode,
	); err != nil {
		return model.GovernanceWebhook{}, err
	}
	if err := json.Unmarshal([]byte(rawEvents), &item.EventTypes); err != nil {
		return model.GovernanceWebhook{}, fmt.Errorf("decode webhook event_types: %w", err)
	}
	if item.EventTypes == nil {
		item.EventTypes = []string{}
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
	var lastDeliveryAt sql.NullTime
	var lastStatus sql.NullString
	var lastCode sql.NullInt64
	if err := s.Scan(
		&rec.ID,
		&rec.Name,
		&rec.URL,
		&rec.SigningSecretCiphertext,
		&rawEvents,
		&rec.IsActive,
		&rec.CreatedByUserID,
		&rec.CreatedAt,
		&rec.UpdatedAt,
		&lastDeliveryAt,
		&lastStatus,
		&lastCode,
	); err != nil {
		return model.GovernanceWebhookRecord{}, err
	}
	if err := json.Unmarshal([]byte(rawEvents), &rec.EventTypes); err != nil {
		return model.GovernanceWebhookRecord{}, fmt.Errorf("decode webhook event_types: %w", err)
	}
	if rec.EventTypes == nil {
		rec.EventTypes = []string{}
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
