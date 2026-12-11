package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// RunbookTargetRepository persists admin-governed safe runbook execution targets
// (webhook, k8s_api, ci_pipeline) with Vault-sealed secrets and monotonic
// anti-TOCTOU version numbers ([W1-P0-7]).
type RunbookTargetRepository struct {
	db *sql.DB
}

// NewRunbookTargetRepository constructs a MySQL-backed RunbookTargetRepository.
func NewRunbookTargetRepository(db *sql.DB) *RunbookTargetRepository {
	return &RunbookTargetRepository{db: db}
}

const runbookTargetSelectCols = `
	id, name, target_type, description, config_json,
	secret_ref, secret_ciphertext, secret_key_id,
	enabled, version, created_by_user_id, updated_by_user_id, created_at, updated_at
`

func (r *RunbookTargetRepository) ListRunbookTargets(ctx context.Context) ([]model.RunbookTarget, error) {
	rows, err := r.db.QueryContext(ctx, `select `+runbookTargetSelectCols+` from runbook_targets order by name asc, id asc`)
	if err != nil {
		return nil, fmt.Errorf("list runbook targets: %w", err)
	}
	defer rows.Close()

	items := make([]model.RunbookTarget, 0)
	for rows.Next() {
		rec, scanErr := scanRunbookTargetRecord(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec.RunbookTarget)
	}
	return items, rows.Err()
}

func (r *RunbookTargetRepository) GetRunbookTargetByID(ctx context.Context, id uint64) (*model.RunbookTargetRecord, error) {
	rec, err := scanRunbookTargetRecord(r.db.QueryRowContext(ctx, `select `+runbookTargetSelectCols+` from runbook_targets where id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrRunbookTargetNotFound
		}
		return nil, fmt.Errorf("get runbook target: %w", err)
	}
	return &rec, nil
}

func (r *RunbookTargetRepository) CreateRunbookTargetWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.RunbookTargetRecord,
	now time.Time,
) (model.RunbookTarget, error) {
	cfgRaw, err := json.Marshal(rec.Config)
	if err != nil {
		return model.RunbookTarget{}, fmt.Errorf("marshal runbook target config: %w", err)
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookTarget{}, fmt.Errorf("begin create runbook target tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := now.UTC().Truncate(time.Microsecond)
	var refArg, ctArg, keyArg any
	if rec.SecretCiphertext != "" {
		refArg = rec.SecretRef
		ctArg = rec.SecretCiphertext
		keyArg = rec.SecretKeyID
	}
	res, err := tx.ExecContext(ctx, `
		insert into runbook_targets (
			name, target_type, description, config_json,
			secret_ref, secret_ciphertext, secret_key_id,
			enabled, version, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
	`, rec.Name, rec.TargetType, rec.Description, string(cfgRaw),
		refArg, ctArg, keyArg, boolToTinyInt(rec.Enabled), actorUserID, nowUTC, nowUTC)
	if err != nil {
		if conflict := classifyRunbookTargetError(err); conflict != nil {
			return model.RunbookTarget{}, conflict
		}
		return model.RunbookTarget{}, fmt.Errorf("insert runbook target: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.RunbookTarget{}, err
	}
	targetID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "runbookTarget.id", Operation: model.AuditChangeAdd, After: targetID},
		{Field: "runbookTarget.name", Operation: model.AuditChangeAdd, After: rec.Name},
		{Field: "runbookTarget.targetType", Operation: model.AuditChangeAdd, After: rec.TargetType},
		{Field: "runbookTarget.enabled", Operation: model.AuditChangeAdd, After: rec.Enabled},
		{Field: "runbookTarget.hasSecret", Operation: model.AuditChangeAdd, After: rec.SecretCiphertext != ""},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "runbook.target.created", changes); err != nil {
		return model.RunbookTarget{}, err
	}

	created, err := scanRunbookTargetRecord(tx.QueryRowContext(ctx, `select `+runbookTargetSelectCols+` from runbook_targets where id = ?`, targetID))
	if err != nil {
		return model.RunbookTarget{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookTarget{}, fmt.Errorf("commit create runbook target tx: %w", err)
	}
	return created.RunbookTarget, nil
}

// UpdateRunbookTargetWithAudit atomically mutates a target and unconditionally
// increments runbook_targets.version = version + 1 so any pending/approved
// execution pinned to an older target version fails with 409 target_version_changed ([W1-P0-7]).
func (r *RunbookTargetRepository) UpdateRunbookTargetWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.RunbookTargetRecord,
	now time.Time,
) (model.RunbookTarget, error) {
	cfgRaw, err := json.Marshal(rec.Config)
	if err != nil {
		return model.RunbookTarget{}, fmt.Errorf("marshal runbook target config: %w", err)
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.RunbookTarget{}, fmt.Errorf("begin update runbook target tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanRunbookTargetRecord(tx.QueryRowContext(ctx, `select `+runbookTargetSelectCols+` from runbook_targets where id = ? for update`, rec.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.RunbookTarget{}, service.ErrRunbookTargetNotFound
		}
		return model.RunbookTarget{}, err
	}

	var refArg, ctArg, keyArg any
	if rec.SecretCiphertext != "" {
		refArg = rec.SecretRef
		ctArg = rec.SecretCiphertext
		keyArg = rec.SecretKeyID
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update runbook_targets
		set name = ?, description = ?, config_json = ?,
		    secret_ref = ?, secret_ciphertext = ?, secret_key_id = ?,
		    enabled = ?, version = version + 1, updated_by_user_id = ?, updated_at = ?
		where id = ?
	`, rec.Name, rec.Description, string(cfgRaw),
		refArg, ctArg, keyArg, boolToTinyInt(rec.Enabled), actorUserID, nowUTC, cur.ID); err != nil {
		if conflict := classifyRunbookTargetError(err); conflict != nil {
			return model.RunbookTarget{}, conflict
		}
		return model.RunbookTarget{}, fmt.Errorf("update runbook target: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runbookTarget.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "runbookTarget.name", Operation: model.AuditChangeUpdate, Before: cur.Name, After: rec.Name},
		{Field: "runbookTarget.enabled", Operation: model.AuditChangeUpdate, Before: cur.Enabled, After: rec.Enabled},
		{Field: "runbookTarget.version", Operation: model.AuditChangeUpdate, Before: cur.Version, After: cur.Version + 1},
		{Field: "runbookTarget.hasSecret", Operation: model.AuditChangeUpdate, Before: cur.HasSecret, After: rec.SecretCiphertext != ""},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "runbook.target.updated", changes); err != nil {
		return model.RunbookTarget{}, err
	}

	updated, err := scanRunbookTargetRecord(tx.QueryRowContext(ctx, `select `+runbookTargetSelectCols+` from runbook_targets where id = ?`, cur.ID))
	if err != nil {
		return model.RunbookTarget{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunbookTarget{}, fmt.Errorf("commit update runbook target tx: %w", err)
	}
	return updated.RunbookTarget, nil
}

func (r *RunbookTargetRepository) DeleteRunbookTargetWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete runbook target tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanRunbookTargetRecord(tx.QueryRowContext(ctx, `select `+runbookTargetSelectCols+` from runbook_targets where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrRunbookTargetNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from runbook_targets where id = ?`, id); err != nil {
		if conflict := classifyRunbookTargetError(err); conflict != nil {
			return conflict
		}
		return fmt.Errorf("delete runbook target: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "runbookTarget.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "runbookTarget.name", Operation: model.AuditChangeRemove, Before: cur.Name},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "runbook.target.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// RewrapRunbookTargetSecretsWithAudit re-encrypts legacy-keyed runbook_targets
// auth secrets under primaryKeyID without bumping target.version (plaintext
// credentials unchanged) and records a counts-only audit event ([W1-P0-7]).
func (r *RunbookTargetRepository) RewrapRunbookTargetSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(secretRef, keyID, ciphertext string) (newKeyID, newCiphertext string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("begin runbook target vault rewrap tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select id, secret_ref, secret_key_id, secret_ciphertext
		from runbook_targets
		where secret_ciphertext is not null and secret_ref is not null
		order by id asc
		for update
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("lock runbook target secrets for rewrap: %w", err)
	}
	type rowItem struct {
		id         uint64
		secretRef  string
		keyID      string
		ciphertext string
	}
	var list []rowItem
	for rows.Next() {
		var it rowItem
		var keyID sql.NullString
		if scanErr := rows.Scan(&it.id, &it.secretRef, &keyID, &it.ciphertext); scanErr != nil {
			_ = rows.Close()
			return model.QueryCredentialSecretRewrapResult{}, scanErr
		}
		if keyID.Valid {
			it.keyID = keyID.String
		}
		list = append(list, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	_ = rows.Close()

	res := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(list),
	}
	for _, it := range list {
		newKeyID, newCT, changed, fnErr := rewrapFn(it.secretRef, it.keyID, it.ciphertext)
		if fnErr != nil {
			return model.QueryCredentialSecretRewrapResult{}, fnErr
		}
		if !changed {
			res.SkippedCount++
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			update runbook_targets
			set secret_ciphertext = ?, secret_key_id = ?, updated_at = now(6)
			where id = ?
		`, newCT, newKeyID, it.id); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped runbook target %d: %w", it.id, err)
		}
		res.RewrappedCount++
	}

	if res.RewrappedCount > 0 {
		changes := []model.AuditChange{
			{Field: "vault.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "runbookTarget.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "runbookTarget.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertCredentialSecretAuditTx(ctx, tx, actorUserID, "runbook.target.vault_rewrapped", changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("commit runbook target vault rewrap tx: %w", err)
	}
	return res, nil
}

func scanRunbookTargetRecord(s alertRowScanner) (model.RunbookTargetRecord, error) {
	var rec model.RunbookTargetRecord
	var cfgRaw []byte
	var secretRef, secretCT, secretKeyID sql.NullString
	var enabledInt int
	var updatedBy sql.Null[uint64]
	if err := s.Scan(
		&rec.ID, &rec.Name, &rec.TargetType, &rec.Description, &cfgRaw,
		&secretRef, &secretCT, &secretKeyID,
		&enabledInt, &rec.Version, &rec.CreatedByUserID, &updatedBy, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.RunbookTargetRecord{}, err
	}
	if len(cfgRaw) > 0 {
		if err := json.Unmarshal(cfgRaw, &rec.Config); err != nil {
			return model.RunbookTargetRecord{}, fmt.Errorf("unmarshal runbook target config: %w", err)
		}
	}
	if secretRef.Valid {
		rec.SecretRef = secretRef.String
	}
	if secretCT.Valid && secretCT.String != "" {
		rec.SecretCiphertext = secretCT.String
		rec.HasSecret = true
	}
	if secretKeyID.Valid {
		rec.SecretKeyID = secretKeyID.String
	}
	rec.Enabled = enabledInt != 0
	rec.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, nil
}

func classifyRunbookTargetError(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return nil
	}
	switch me.Number {
	case 1062:
		if strings.Contains(me.Message, "uk_runbook_targets_name") {
			return service.ErrRunbookTargetConflict
		}
		return service.ErrConflict
	case 1451:
		return service.ErrRunbookTargetInUse
	default:
		return nil
	}
}
