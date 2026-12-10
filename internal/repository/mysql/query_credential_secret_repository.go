package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	queryCredentialSecretCreatedEvent  = "query.credential.secret_created"
	queryCredentialSecretRotatedEvent  = "query.credential.secret_rotated"
	queryCredentialSecretDeletedEvent  = "query.credential.secret_deleted"
	queryCredentialVaultRewrappedEvent = "query.credential.vault_rewrapped"
)

// QueryCredentialSecretRepository persists AES-256-GCM encrypted managed query
// target credentials and their atomic metadata-only audit trail.
type QueryCredentialSecretRepository struct {
	db *sql.DB
}

// NewQueryCredentialSecretRepository constructs a MySQL-backed repository for
// managed query credential secrets.
func NewQueryCredentialSecretRepository(db *sql.DB) *QueryCredentialSecretRepository {
	return &QueryCredentialSecretRepository{db: db}
}

// GetSecretByRef fetches one encrypted managed credential row by validated ref.
func (r *QueryCredentialSecretRepository) GetSecretByRef(ctx context.Context, credentialRef string) (model.QueryCredentialSecretRecord, error) {
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return model.QueryCredentialSecretRecord{}, err
	}
	var rec model.QueryCredentialSecretRecord
	err := r.db.QueryRowContext(ctx, `
		select id, credential_ref, key_id, dsn_ciphertext, updated_by_user_id, rotated_at, created_at, updated_at
		from query_credential_secrets
		where credential_ref = ?
	`, credentialRef).Scan(
		&rec.ID,
		&rec.CredentialRef,
		&rec.KeyID,
		&rec.DSNCiphertext,
		&rec.UpdatedByUserID,
		&rec.RotatedAt,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.QueryCredentialSecretRecord{}, service.ErrQueryCredentialSecretNotFound
		}
		return model.QueryCredentialSecretRecord{}, fmt.Errorf("get managed credential secret: %w", err)
	}
	rec.RotatedAt = rec.RotatedAt.UTC()
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, nil
}

// ListSecretSummaries returns metadata-only rows ordered by credential_ref.
// Ciphertext is intentionally excluded from the SELECT projection.
func (r *QueryCredentialSecretRepository) ListSecretSummaries(ctx context.Context) ([]model.QueryCredentialSecretSummary, error) {
	rows, err := r.db.QueryContext(ctx, `
		select credential_ref, key_id, updated_by_user_id, rotated_at, created_at, updated_at
		from query_credential_secrets
		order by credential_ref asc
	`)
	if err != nil {
		return nil, fmt.Errorf("list managed credential secrets: %w", err)
	}
	defer rows.Close()

	items := make([]model.QueryCredentialSecretSummary, 0)
	for rows.Next() {
		item, err := scanQueryCredentialSecretSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan managed credential secret summary: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate managed credential secrets: %w", err)
	}
	return items, nil
}

// UpsertSecretWithAudit atomically creates or rotates a managed encrypted
// secret and writes a non-secret audit event in the same transaction.
func (r *QueryCredentialSecretRepository) UpsertSecretWithAudit(
	ctx context.Context,
	credentialRef, keyID, dsnCiphertext string,
	actorUserID uint64,
) (model.QueryCredentialSecretSummary, bool, error) {
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return model.QueryCredentialSecretSummary{}, false, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("begin upsert managed credential secret tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingID uint64
	var prevKeyID string
	lockErr := tx.QueryRowContext(ctx, `
		select id, key_id
		from query_credential_secrets
		where credential_ref = ?
		for update
	`, credentialRef).Scan(&existingID, &prevKeyID)

	var (
		created   bool
		eventType string
		changes   []model.AuditChange
	)
	switch {
	case errors.Is(lockErr, sql.ErrNoRows):
		created = true
		if _, err := tx.ExecContext(ctx, `
			insert into query_credential_secrets (credential_ref, key_id, dsn_ciphertext, updated_by_user_id, rotated_at)
			values (?, ?, ?, ?, current_timestamp(6))
		`, credentialRef, keyID, dsnCiphertext, actorUserID); err != nil {
			return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("insert managed credential secret: %w", err)
		}
		eventType = queryCredentialSecretCreatedEvent
		changes = []model.AuditChange{
			{Field: "credentialRef", Operation: model.AuditChangeAdd, After: credentialRef},
			{Field: "keyId", Operation: model.AuditChangeAdd, After: keyID},
		}
	case lockErr == nil:
		created = false
		if _, err := tx.ExecContext(ctx, `
			update query_credential_secrets
			set key_id = ?, dsn_ciphertext = ?, updated_by_user_id = ?, rotated_at = current_timestamp(6)
			where id = ?
		`, keyID, dsnCiphertext, actorUserID, existingID); err != nil {
			return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("rotate managed credential secret: %w", err)
		}
		eventType = queryCredentialSecretRotatedEvent
		changes = []model.AuditChange{
			{Field: "credentialRef", Operation: model.AuditChangeUpdate, After: credentialRef},
			{Field: "keyId", Operation: model.AuditChangeUpdate, Before: prevKeyID, After: keyID},
			{Field: "secretRotated", Operation: model.AuditChangeUpdate, After: true},
		}
	default:
		return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("lock managed credential secret: %w", lockErr)
	}

	if err := insertCredentialSecretAuditTx(ctx, tx, actorUserID, eventType, changes); err != nil {
		return model.QueryCredentialSecretSummary{}, false, err
	}

	row := tx.QueryRowContext(ctx, `
		select credential_ref, key_id, updated_by_user_id, rotated_at, created_at, updated_at
		from query_credential_secrets
		where credential_ref = ?
	`, credentialRef)
	summary, err := scanQueryCredentialSecretSummary(row)
	if err != nil {
		return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("read upserted managed credential secret: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.QueryCredentialSecretSummary{}, false, fmt.Errorf("commit upsert managed credential secret tx: %w", err)
	}
	return summary, created, nil
}

// DeleteSecretWithAudit atomically deletes a managed encrypted secret and
// records a non-secret query.credential.secret_deleted audit event.
func (r *QueryCredentialSecretRepository) DeleteSecretWithAudit(
	ctx context.Context,
	credentialRef string,
	actorUserID uint64,
) error {
	if err := model.ValidateCredentialRef(credentialRef); err != nil {
		return err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete managed credential secret tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var existingID uint64
	var prevKeyID string
	err = tx.QueryRowContext(ctx, `
		select id, key_id
		from query_credential_secrets
		where credential_ref = ?
		for update
	`, credentialRef).Scan(&existingID, &prevKeyID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrQueryCredentialSecretNotFound
		}
		return fmt.Errorf("lock managed credential secret for delete: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `delete from query_credential_secrets where id = ?`, existingID); err != nil {
		return fmt.Errorf("delete managed credential secret: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "credentialRef", Operation: model.AuditChangeRemove, Before: credentialRef},
		{Field: "keyId", Operation: model.AuditChangeRemove, Before: prevKeyID},
	}
	if err := insertCredentialSecretAuditTx(ctx, tx, actorUserID, queryCredentialSecretDeletedEvent, changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete managed credential secret tx: %w", err)
	}
	return nil
}

// RewrapSecretsWithAudit locks all rows in query_credential_secrets in a single
// transaction, re-encrypts any legacy-keyed ciphertexts via rewrap, updates
// key_id/dsn_ciphertext/rotated_at (and updated_by_user_id when actorUserID > 0),
// and records one counts-only query.credential.vault_rewrapped audit event.
func (r *QueryCredentialSecretRepository) RewrapSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrap service.QueryCredentialSecretRewrapFunc,
) (model.QueryCredentialSecretRewrapResult, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("begin vault rewrap tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select id, credential_ref, key_id, dsn_ciphertext, updated_by_user_id, rotated_at, created_at, updated_at
		from query_credential_secrets
		order by id asc
		for update
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("lock managed credential secrets for rewrap: %w", err)
	}

	var records []model.QueryCredentialSecretRecord
	for rows.Next() {
		var rec model.QueryCredentialSecretRecord
		if err := rows.Scan(
			&rec.ID,
			&rec.CredentialRef,
			&rec.KeyID,
			&rec.DSNCiphertext,
			&rec.UpdatedByUserID,
			&rec.RotatedAt,
			&rec.CreatedAt,
			&rec.UpdatedAt,
		); err != nil {
			_ = rows.Close()
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("scan managed credential secret for rewrap: %w", err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("iterate managed credential secrets for rewrap: %w", err)
	}
	if err := rows.Close(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("close managed credential secrets cursor: %w", err)
	}

	result := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(records),
	}
	for _, rec := range records {
		newKeyID, newCiphertext, didRewrap, err := rewrap(rec)
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
		if !didRewrap {
			result.SkippedCount++
			continue
		}
		if actorUserID > 0 {
			if _, err := tx.ExecContext(ctx, `
				update query_credential_secrets
				set key_id = ?, dsn_ciphertext = ?, updated_by_user_id = ?, rotated_at = current_timestamp(6)
				where id = ?
			`, newKeyID, newCiphertext, actorUserID, rec.ID); err != nil {
				return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped managed credential secret: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				update query_credential_secrets
				set key_id = ?, dsn_ciphertext = ?, rotated_at = current_timestamp(6)
				where id = ?
			`, newKeyID, newCiphertext, rec.ID); err != nil {
				return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped managed credential secret: %w", err)
			}
		}
		result.RewrappedCount++
	}

	changes := []model.AuditChange{
		{Field: "primaryKeyId", Operation: model.AuditChangeUpdate, After: result.PrimaryKeyID},
		{Field: "totalCount", Operation: model.AuditChangeUpdate, After: result.TotalCount},
		{Field: "rewrappedCount", Operation: model.AuditChangeUpdate, After: result.RewrappedCount},
		{Field: "skippedCount", Operation: model.AuditChangeUpdate, After: result.SkippedCount},
	}
	if err := insertCredentialSecretAuditTx(ctx, tx, actorUserID, queryCredentialVaultRewrappedEvent, changes); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("commit vault rewrap tx: %w", err)
	}
	return result, nil
}

func insertCredentialSecretAuditTx(ctx context.Context, tx *sql.Tx, actorUserID uint64, eventType string, changes []model.AuditChange) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal credential secret audit changes: %w", err)
		}
		encoded = string(raw)
	}
	var actorArg any
	if actorUserID > 0 {
		actorArg = actorUserID
	}
	_, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, null, ?, 'succeeded', ?, utc_timestamp())
	`, actorArg, eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", eventType, err)
	}
	return nil
}

type credentialSecretRowScanner interface {
	Scan(dest ...any) error
}

func scanQueryCredentialSecretSummary(s credentialSecretRowScanner) (model.QueryCredentialSecretSummary, error) {
	var item model.QueryCredentialSecretSummary
	if err := s.Scan(
		&item.CredentialRef,
		&item.KeyID,
		&item.UpdatedByUserID,
		&item.RotatedAt,
		&item.CreatedAt,
		&item.UpdatedAt,
	); err != nil {
		return model.QueryCredentialSecretSummary{}, err
	}
	item.RotatedAt = item.RotatedAt.UTC()
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	return item, nil
}
