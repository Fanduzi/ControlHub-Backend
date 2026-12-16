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

// DBDiagnosticsRepository persists Vault-sealed db_diagnostic_credentials
// (secret table #8), host/port-pinned db_diagnostic_targets, and
// generation-scoped db_diagnostic_snapshots with fail-closed audits.
type DBDiagnosticsRepository struct {
	db                      *sql.DB
	beforeScopedPruneDelete func(ctx context.Context, candidateIDs []uint64)
}

// NewDBDiagnosticsRepository constructs a MySQL-backed DBDiagnosticsRepository.
func NewDBDiagnosticsRepository(db *sql.DB) *DBDiagnosticsRepository {
	return &DBDiagnosticsRepository{db: db}
}

// SetBeforeScopedPruneDeleteHook registers an optional deterministic test hook
// invoked between scoped snapshot candidate selection and the atomic joined
// DELETE so integration tests can interleave concurrent resource reassignment.
func (r *DBDiagnosticsRepository) SetBeforeScopedPruneDeleteHook(fn func(ctx context.Context, candidateIDs []uint64)) {
	r.beforeScopedPruneDelete = fn
}

const dbDiagCredSelectCols = `
	id, name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
	last_tested_at, last_test_flavor, last_test_version, last_capabilities_json,
	version, created_by_user_id, updated_by_user_id, rotated_at, created_at, updated_at
`

func (r *DBDiagnosticsRepository) ListCredentials(ctx context.Context) ([]model.DBDiagCredential, error) {
	rows, err := r.db.QueryContext(ctx, `select `+dbDiagCredSelectCols+` from db_diagnostic_credentials order by name asc, id asc`)
	if err != nil {
		return nil, fmt.Errorf("list db diagnostic credentials: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBDiagCredential, 0)
	for rows.Next() {
		rec, scanErr := scanDBDiagCredRecord(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec.DBDiagCredential)
	}
	return items, rows.Err()
}

func (r *DBDiagnosticsRepository) GetCredentialByID(ctx context.Context, id uint64) (*model.DBDiagCredentialRecord, error) {
	rec, err := scanDBDiagCredRecord(r.db.QueryRowContext(ctx, `select `+dbDiagCredSelectCols+` from db_diagnostic_credentials where id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDBDiagCredentialNotFound
		}
		return nil, fmt.Errorf("get db diagnostic credential: %w", err)
	}
	return &rec, nil
}

func (r *DBDiagnosticsRepository) CreateCredentialWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.DBDiagCredentialRecord,
	now time.Time,
) (model.DBDiagCredential, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBDiagCredential{}, fmt.Errorf("begin create db diag credential tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
	`, rec.Name, rec.Engine, rec.CredentialKind, rec.SecretRef, rec.DSNCiphertext, rec.KeyID,
		actorUserID, nowUTC, nowUTC, nowUTC)
	if err != nil {
		if mapped := classifyDBDiagError(err); mapped != nil {
			return model.DBDiagCredential{}, mapped
		}
		return model.DBDiagCredential{}, fmt.Errorf("insert db diagnostic credential: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.DBDiagCredential{}, err
	}
	credID := uint64(id64)

	// Audit strictly metadata only — NEVER secret_ref, dsn, or ciphertext.
	changes := []model.AuditChange{
		{Field: "dbDiagCredential.id", Operation: model.AuditChangeAdd, After: credID},
		{Field: "dbDiagCredential.name", Operation: model.AuditChangeAdd, After: rec.Name},
		{Field: "dbDiagCredential.engine", Operation: model.AuditChangeAdd, After: rec.Engine},
		{Field: "dbDiagCredential.credentialKind", Operation: model.AuditChangeAdd, After: rec.CredentialKind},
		{Field: "dbDiagCredential.keyId", Operation: model.AuditChangeAdd, After: rec.KeyID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "db_diag.credential.created", changes); err != nil {
		return model.DBDiagCredential{}, err
	}

	created, err := scanDBDiagCredRecord(tx.QueryRowContext(ctx, `select `+dbDiagCredSelectCols+` from db_diagnostic_credentials where id = ?`, credID))
	if err != nil {
		return model.DBDiagCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBDiagCredential{}, fmt.Errorf("commit create db diag credential tx: %w", err)
	}
	return created.DBDiagCredential, nil
}

func (r *DBDiagnosticsRepository) UpdateCredentialWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	name string,
	newCiphertext, newKeyID *string,
	loadedVersion uint64,
	expectedVersion *uint64,
	now time.Time,
) (model.DBDiagCredential, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBDiagCredential{}, fmt.Errorf("begin update db diag credential tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBDiagCredRecord(tx.QueryRowContext(ctx, `select `+dbDiagCredSelectCols+` from db_diagnostic_credentials where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DBDiagCredential{}, service.ErrDBDiagCredentialNotFound
		}
		return model.DBDiagCredential{}, err
	}
	if cur.Version != loadedVersion || (expectedVersion != nil && cur.Version != *expectedVersion) {
		return model.DBDiagCredential{}, service.ErrDBDiagCredentialConflict
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	rotated := newCiphertext != nil && newKeyID != nil
	ct := cur.DSNCiphertext
	keyID := cur.KeyID
	rotatedAt := cur.RotatedAt.UTC().Truncate(time.Microsecond)
	if rotated {
		ct = *newCiphertext
		keyID = *newKeyID
		rotatedAt = nowUTC
		if _, err := tx.ExecContext(ctx, `
			update db_diagnostic_credentials
			set name = ?, dsn_ciphertext = ?, key_id = ?,
			    last_tested_at = null, last_test_flavor = null,
			    last_test_version = null, last_capabilities_json = null,
			    version = version + 1, updated_by_user_id = ?,
			    rotated_at = ?, updated_at = ?
			where id = ?
		`, name, ct, keyID, actorUserID, rotatedAt, nowUTC, cur.ID); err != nil {
			if mapped := classifyDBDiagError(err); mapped != nil {
				return model.DBDiagCredential{}, mapped
			}
			return model.DBDiagCredential{}, fmt.Errorf("update rotated db diagnostic credential: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			update db_diagnostic_credentials
			set name = ?, version = version + 1, updated_by_user_id = ?, updated_at = ?
			where id = ?
		`, name, actorUserID, nowUTC, cur.ID); err != nil {
			if mapped := classifyDBDiagError(err); mapped != nil {
				return model.DBDiagCredential{}, mapped
			}
			return model.DBDiagCredential{}, fmt.Errorf("update db diagnostic credential: %w", err)
		}
	}

	eventType := "db_diag.credential.updated"
	if rotated {
		eventType = "db_diag.credential.rotated"
	}
	changes := []model.AuditChange{
		{Field: "dbDiagCredential.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "dbDiagCredential.name", Operation: model.AuditChangeUpdate, Before: cur.Name, After: name},
		{Field: "dbDiagCredential.keyId", Operation: model.AuditChangeUpdate, Before: cur.KeyID, After: keyID},
		{Field: "dbDiagCredential.rotated", Operation: model.AuditChangeUpdate, After: rotated},
		{Field: "dbDiagCredential.version", Operation: model.AuditChangeUpdate, Before: cur.Version, After: cur.Version + 1},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, eventType, changes); err != nil {
		return model.DBDiagCredential{}, err
	}

	updated, err := scanDBDiagCredRecord(tx.QueryRowContext(ctx, `select `+dbDiagCredSelectCols+` from db_diagnostic_credentials where id = ?`, cur.ID))
	if err != nil {
		return model.DBDiagCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBDiagCredential{}, fmt.Errorf("commit update db diag credential tx: %w", err)
	}
	return updated.DBDiagCredential, nil
}

func (r *DBDiagnosticsRepository) DeleteCredentialWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete db diag credential tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBDiagCredRecord(tx.QueryRowContext(ctx, `select `+dbDiagCredSelectCols+` from db_diagnostic_credentials where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrDBDiagCredentialNotFound
		}
		return err
	}
	var inUse bool
	if err := tx.QueryRowContext(ctx, `
		select exists(
			select 1 from db_diagnostic_targets
			where diag_credential_id = ? or remediation_credential_id = ?
			limit 1
		)
	`, cur.ID, cur.ID).Scan(&inUse); err != nil {
		return fmt.Errorf("check db diagnostic credential references: %w", err)
	}
	if inUse {
		return service.ErrDBDiagCredentialInUse
	}
	if _, err := tx.ExecContext(ctx, `delete from db_diagnostic_credentials where id = ?`, cur.ID); err != nil {
		if mapped := classifyDBDiagError(err); mapped != nil {
			return mapped
		}
		return fmt.Errorf("delete db diagnostic credential: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "dbDiagCredential.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "dbDiagCredential.name", Operation: model.AuditChangeRemove, Before: cur.Name},
		{Field: "dbDiagCredential.engine", Operation: model.AuditChangeRemove, Before: cur.Engine},
		{Field: "dbDiagCredential.credentialKind", Operation: model.AuditChangeRemove, Before: cur.CredentialKind},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "db_diag.credential.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *DBDiagnosticsRepository) RecordCredentialTestWithAudit(
	ctx context.Context,
	actorUserID, id, expectedVersion uint64,
	flavor, version string,
	caps *model.DBDiagCapabilities,
	reachable, overprivileged bool,
	now time.Time,
) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin record db diag cred test tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var lockedVersion uint64
	if err := tx.QueryRowContext(ctx, `select version from db_diagnostic_credentials where id = ? for update`, id).Scan(&lockedVersion); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrDBDiagCredentialNotFound
		}
		return fmt.Errorf("lock db diag credential for test metadata: %w", err)
	}
	if lockedVersion != expectedVersion {
		return service.ErrDBDiagCredentialConflict
	}

	var capsArg any
	if caps != nil {
		raw, mErr := json.Marshal(caps)
		if mErr != nil {
			return fmt.Errorf("marshal capabilities: %w", mErr)
		}
		capsArg = string(raw)
	}
	var flavorArg, versionArg any
	if flavor != "" {
		flavorArg = flavor
	}
	if version != "" {
		versionArg = version
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update db_diagnostic_credentials
		set last_tested_at = ?, last_test_flavor = ?, last_test_version = ?, last_capabilities_json = ?
		where id = ? and version = ?
	`, nowUTC, flavorArg, versionArg, capsArg, id, expectedVersion); err != nil {
		return fmt.Errorf("update db diag credential test metadata: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "dbDiagCredential.id", Operation: model.AuditChangeUpdate, After: id},
		{Field: "dbDiagCredential.version", Operation: model.AuditChangeUpdate, After: expectedVersion},
		{Field: "dbDiagCredential.reachable", Operation: model.AuditChangeUpdate, After: reachable},
		{Field: "dbDiagCredential.flavor", Operation: model.AuditChangeUpdate, After: flavor},
		{Field: "dbDiagCredential.overprivileged", Operation: model.AuditChangeUpdate, After: overprivileged},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "db_diag.credential.tested", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// RewrapCredentialSecretsWithAudit re-encrypts legacy-keyed
// db_diagnostic_credentials ciphertexts onto primaryKeyID without holding
// InnoDB row locks across KMS RPCs, using lock-free optimistic CAS
// (WHERE id = ? AND dsn_ciphertext = ?) and writing a counts-only audit event.
func (r *DBDiagnosticsRepository) RewrapCredentialSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(row service.DBDiagCredentialRewrapRow) (newCT, newKeyID string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, credential_kind, secret_ref, dsn_ciphertext, key_id
		from db_diagnostic_credentials
		order by id asc
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("list db diagnostic credentials for rewrap: %w", err)
	}
	var items []service.DBDiagCredentialRewrapRow
	for rows.Next() {
		var row service.DBDiagCredentialRewrapRow
		if scanErr := rows.Scan(&row.ID, &row.CredentialKind, &row.SecretRef, &row.DSNCiphertext, &row.KeyID); scanErr != nil {
			_ = rows.Close()
			return model.QueryCredentialSecretRewrapResult{}, scanErr
		}
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.QueryCredentialSecretRewrapResult{}, err
	}
	_ = rows.Close()

	res := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(items),
	}
	for _, it := range items {
		newCT, newKeyID, changed, fnErr := rewrapFn(it)
		if fnErr != nil {
			return model.QueryCredentialSecretRewrapResult{}, fnErr
		}
		if !changed {
			res.SkippedCount++
			continue
		}
		var execRes sql.Result
		if actorUserID > 0 {
			execRes, err = r.db.ExecContext(ctx, `
				update db_diagnostic_credentials
				set dsn_ciphertext = ?, key_id = ?, updated_by_user_id = ?, updated_at = now(6)
				where id = ? and dsn_ciphertext collate utf8mb4_0900_bin = ?
			`, newCT, newKeyID, actorUserID, it.ID, it.DSNCiphertext)
		} else {
			execRes, err = r.db.ExecContext(ctx, `
				update db_diagnostic_credentials
				set dsn_ciphertext = ?, key_id = ?, updated_at = now(6)
				where id = ? and dsn_ciphertext collate utf8mb4_0900_bin = ?
			`, newCT, newKeyID, it.ID, it.DSNCiphertext)
		}
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped db diagnostic credential %d: %w", it.ID, err)
		}
		affected, err := execRes.RowsAffected()
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("read rewrapped db diagnostic credential %d rows affected: %w", it.ID, err)
		}
		if affected == 0 {
			res.SkippedCount++
			continue
		}
		res.RewrappedCount++
	}

	if actorUserID > 0 || res.RewrappedCount > 0 {
		changes := []model.AuditChange{
			{Field: "dbDiagCredential.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "dbDiagCredential.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "dbDiagCredential.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "dbDiagCredential.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertStandaloneVaultAudit(ctx, r.db, actorUserID, "db_diag.credential.vault_rewrapped", changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	return res, nil
}

func scanDBDiagCredRecord(s alertRowScanner) (model.DBDiagCredentialRecord, error) {
	var rec model.DBDiagCredentialRecord
	var lastTested sql.NullTime
	var lastFlavor, lastVersion sql.NullString
	var lastCaps []byte
	var updatedBy sql.Null[uint64]
	if err := s.Scan(
		&rec.ID, &rec.Name, &rec.Engine, &rec.CredentialKind, &rec.SecretRef, &rec.DSNCiphertext, &rec.KeyID,
		&lastTested, &lastFlavor, &lastVersion, &lastCaps,
		&rec.Version, &rec.CreatedByUserID, &updatedBy, &rec.RotatedAt, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.DBDiagCredentialRecord{}, err
	}
	rec.LastTestedAt = nullTimeToPtr(lastTested)
	rec.LastTestFlavor = nullStringToPtr(lastFlavor)
	rec.LastTestVersion = nullStringToPtr(lastVersion)
	if len(lastCaps) > 0 {
		var caps model.DBDiagCapabilities
		if err := json.Unmarshal(lastCaps, &caps); err == nil {
			rec.LastCapabilities = &caps
		}
	}
	rec.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	rec.RotatedAt = rec.RotatedAt.UTC()
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, nil
}

func classifyDBDiagError(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return nil
	}
	switch me.Number {
	case 1062:
		switch {
		case strings.Contains(me.Message, "uk_db_diag_creds_name"), strings.Contains(me.Message, "uk_db_diag_creds_secret_ref"):
			return service.ErrDBDiagCredentialConflict
		case strings.Contains(me.Message, "uk_db_diag_targets_resource"):
			return service.ErrDBDiagTargetConflict
		default:
			return service.ErrConflict
		}
	case 1451:
		return service.ErrDBDiagCredentialInUse
	default:
		return nil
	}
}

func nullableUint64MetricPtr(v *uint64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableInt64Ptr(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullableFloat64Ptr(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

var _ service.DBDiagnosticsRepository = (*DBDiagnosticsRepository)(nil)
