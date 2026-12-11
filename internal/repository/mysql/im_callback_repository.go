package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// IMCallbackRepository persists im_callback_configs, user_im_identities, and
// im_callback_nonces with atomic audit events and Vault keyring rewrap support.
type IMCallbackRepository struct {
	db *sql.DB
}

// NewIMCallbackRepository constructs a MySQL-backed IMCallbackRepository.
func NewIMCallbackRepository(db *sql.DB) *IMCallbackRepository {
	return &IMCallbackRepository{db: db}
}

const imCallbackSelectCols = `
	id, callback_key, name, provider, expected_tenant_id,
	signing_secret_ciphertext, signing_secret_key_id,
	verification_token_ciphertext, verification_token_key_id,
	is_active, version, created_by_user_id, updated_by_user_id,
	last_received_at, created_at, updated_at
`

func (r *IMCallbackRepository) ListIMCallbackConfigs(ctx context.Context) ([]model.IMCallbackConfig, error) {
	rows, err := r.db.QueryContext(ctx, `select `+imCallbackSelectCols+` from im_callback_configs order by name asc, id asc`)
	if err != nil {
		return nil, fmt.Errorf("list im callback configs: %w", err)
	}
	defer rows.Close()

	items := make([]model.IMCallbackConfig, 0)
	for rows.Next() {
		rec, scanErr := scanIMCallbackConfigRecord(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec.IMCallbackConfig)
	}
	return items, rows.Err()
}

func (r *IMCallbackRepository) GetIMCallbackConfigByID(ctx context.Context, id uint64) (*model.IMCallbackConfigRecord, error) {
	rec, err := scanIMCallbackConfigRecord(r.db.QueryRowContext(ctx, `select `+imCallbackSelectCols+` from im_callback_configs where id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrIMCallbackConfigNotFound
		}
		return nil, fmt.Errorf("get im callback config by id: %w", err)
	}
	return &rec, nil
}

func (r *IMCallbackRepository) GetIMCallbackConfigByKey(ctx context.Context, callbackKey string) (*model.IMCallbackConfigRecord, error) {
	rec, err := scanIMCallbackConfigRecord(r.db.QueryRowContext(ctx, `select `+imCallbackSelectCols+` from im_callback_configs where callback_key = ?`, callbackKey))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrIMCallbackConfigNotFound
		}
		return nil, fmt.Errorf("get im callback config by key: %w", err)
	}
	return &rec, nil
}

func (r *IMCallbackRepository) CreateIMCallbackConfigWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.IMCallbackConfigRecord,
	now time.Time,
) (model.IMCallbackConfig, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("begin create im callback config tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := now.UTC().Truncate(time.Microsecond)
	var verCTArg, verKeyArg any
	if rec.VerificationTokenCiphertext != "" {
		verCTArg = rec.VerificationTokenCiphertext
		verKeyArg = rec.VerificationTokenKeyID
	}
	res, err := tx.ExecContext(ctx, `
		insert into im_callback_configs (
			callback_key, name, provider, expected_tenant_id,
			signing_secret_ciphertext, signing_secret_key_id,
			verification_token_ciphertext, verification_token_key_id,
			is_active, version, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
	`, rec.CallbackKey, rec.Name, rec.Provider, rec.ExpectedTenantID,
		rec.SigningSecretCiphertext, rec.SigningSecretKeyID,
		verCTArg, verKeyArg,
		boolToTinyInt(rec.IsActive), actorUserID, nowUTC, nowUTC)
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("insert im callback config: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.IMCallbackConfig{}, err
	}
	cfgID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "imCallback.id", Operation: model.AuditChangeAdd, After: cfgID},
		{Field: "imCallback.name", Operation: model.AuditChangeAdd, After: rec.Name},
		{Field: "imCallback.provider", Operation: model.AuditChangeAdd, After: rec.Provider},
		{Field: "imCallback.expectedTenantId", Operation: model.AuditChangeAdd, After: rec.ExpectedTenantID},
		{Field: "imCallback.isActive", Operation: model.AuditChangeAdd, After: rec.IsActive},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "im_callback.created", changes); err != nil {
		return model.IMCallbackConfig{}, err
	}

	created, err := scanIMCallbackConfigRecord(tx.QueryRowContext(ctx, `select `+imCallbackSelectCols+` from im_callback_configs where id = ?`, cfgID))
	if err != nil {
		return model.IMCallbackConfig{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("commit create im callback config tx: %w", err)
	}
	return created.IMCallbackConfig, nil
}

func (r *IMCallbackRepository) UpdateIMCallbackConfigWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.IMCallbackConfigRecord,
	expectedVersion *uint64,
	now time.Time,
) (model.IMCallbackConfig, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("begin update im callback config tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanIMCallbackConfigRecord(tx.QueryRowContext(ctx, `select `+imCallbackSelectCols+` from im_callback_configs where id = ? for update`, rec.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.IMCallbackConfig{}, service.ErrIMCallbackConfigNotFound
		}
		return model.IMCallbackConfig{}, err
	}
	if expectedVersion != nil && cur.Version != *expectedVersion {
		return model.IMCallbackConfig{}, service.ErrIMCallbackVersionConflict
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	var verCTArg, verKeyArg any
	if rec.VerificationTokenCiphertext != "" {
		verCTArg = rec.VerificationTokenCiphertext
		verKeyArg = rec.VerificationTokenKeyID
	}
	if _, err := tx.ExecContext(ctx, `
		update im_callback_configs
		set name = ?, expected_tenant_id = ?,
		    signing_secret_ciphertext = ?, signing_secret_key_id = ?,
		    verification_token_ciphertext = ?, verification_token_key_id = ?,
		    is_active = ?, version = version + 1, updated_by_user_id = ?, updated_at = ?
		where id = ?
	`, rec.Name, rec.ExpectedTenantID,
		rec.SigningSecretCiphertext, rec.SigningSecretKeyID,
		verCTArg, verKeyArg,
		boolToTinyInt(rec.IsActive), actorUserID, nowUTC, cur.ID); err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("update im callback config: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "imCallback.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "imCallback.name", Operation: model.AuditChangeUpdate, Before: cur.Name, After: rec.Name},
		{Field: "imCallback.expectedTenantId", Operation: model.AuditChangeUpdate, Before: cur.ExpectedTenantID, After: rec.ExpectedTenantID},
		{Field: "imCallback.isActive", Operation: model.AuditChangeUpdate, Before: cur.IsActive, After: rec.IsActive},
		{Field: "imCallback.signingSecretRotated", Operation: model.AuditChangeUpdate, After: rec.SigningSecretCiphertext != cur.SigningSecretCiphertext},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "im_callback.updated", changes); err != nil {
		return model.IMCallbackConfig{}, err
	}

	updated, err := scanIMCallbackConfigRecord(tx.QueryRowContext(ctx, `select `+imCallbackSelectCols+` from im_callback_configs where id = ?`, cur.ID))
	if err != nil {
		return model.IMCallbackConfig{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.IMCallbackConfig{}, fmt.Errorf("commit update im callback config tx: %w", err)
	}
	return updated.IMCallbackConfig, nil
}

func (r *IMCallbackRepository) DeleteIMCallbackConfigWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete im callback config tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanIMCallbackConfigRecord(tx.QueryRowContext(ctx, `select `+imCallbackSelectCols+` from im_callback_configs where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrIMCallbackConfigNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from im_callback_configs where id = ?`, cur.ID); err != nil {
		return fmt.Errorf("delete im callback config: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "imCallback.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "imCallback.name", Operation: model.AuditChangeRemove, Before: cur.Name},
		{Field: "imCallback.provider", Operation: model.AuditChangeRemove, Before: cur.Provider},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "im_callback.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// RewrapIMCallbackSecretsWithAudit re-encrypts im_callback_configs secret
// ciphertexts onto primaryKeyID without holding InnoDB locks across external
// KMS RPCs, committing each changed row via optimistic CAS and recording a
// counts-only audit event.
func (r *IMCallbackRepository) RewrapIMCallbackSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(row service.IMCallbackRewrapRow) (sigCT, sigKeyID, verCT, verKeyID string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, callback_key, signing_secret_ciphertext, signing_secret_key_id,
		       coalesce(verification_token_ciphertext, ''), coalesce(verification_token_key_id, '')
		from im_callback_configs
		order by id asc
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("list im callback secrets for rewrap: %w", err)
	}
	var items []service.IMCallbackRewrapRow
	for rows.Next() {
		var row service.IMCallbackRewrapRow
		if scanErr := rows.Scan(&row.ID, &row.CallbackKey, &row.SigningSecretCiphertext, &row.SigningSecretKeyID, &row.VerificationTokenCiphertext, &row.VerificationTokenKeyID); scanErr != nil {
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
		sigCT, sigKeyID, verCT, verKeyID, changed, fnErr := rewrapFn(it)
		if fnErr != nil {
			return model.QueryCredentialSecretRewrapResult{}, fnErr
		}
		if !changed {
			res.SkippedCount++
			continue
		}
		var verCTArg, verKeyArg any
		if verCT != "" {
			verCTArg = verCT
			verKeyArg = verKeyID
		}
		execRes, err := r.db.ExecContext(ctx, `
			update im_callback_configs
			set signing_secret_ciphertext = ?, signing_secret_key_id = ?,
			    verification_token_ciphertext = ?, verification_token_key_id = ?,
			    updated_at = now(6)
			where id = ?
			  and signing_secret_ciphertext = ?
			  and coalesce(verification_token_ciphertext, '') = ?
		`, sigCT, sigKeyID, verCTArg, verKeyArg, it.ID, it.SigningSecretCiphertext, it.VerificationTokenCiphertext)
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped im callback %d: %w", it.ID, err)
		}
		affected, err := execRes.RowsAffected()
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("read rewrapped im callback %d rows affected: %w", it.ID, err)
		}
		if affected == 0 {
			res.SkippedCount++
			continue
		}
		res.RewrappedCount++
	}

	if actorUserID > 0 || res.RewrappedCount > 0 {
		changes := []model.AuditChange{
			{Field: "imCallback.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "imCallback.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "imCallback.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "imCallback.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertStandaloneVaultAudit(ctx, r.db, actorUserID, "im_callback.vault_rewrapped", changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	return res, nil
}

func (r *IMCallbackRepository) ListUserIMIdentities(ctx context.Context, userID *uint64, provider string) ([]model.UserIMIdentity, error) {
	query := `
		select i.id, i.user_id, coalesce(u.email, ''), coalesce(u.display_name, ''),
		       i.provider, i.external_tenant_id, i.external_user_id, i.display_handle,
		       i.verified_by_user_id, i.created_at, i.updated_at
		from user_im_identities i
		left join users u on u.id = i.user_id
	`
	var conds []string
	var args []any
	if userID != nil {
		conds = append(conds, "i.user_id = ?")
		args = append(args, *userID)
	}
	if provider != "" {
		conds = append(conds, "i.provider = ?")
		args = append(args, provider)
	}
	if len(conds) > 0 {
		query += " where " + strings.Join(conds, " and ")
	}
	query += " order by i.user_id asc, i.provider asc, i.id asc"

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list user im identities: %w", err)
	}
	defer rows.Close()

	items := make([]model.UserIMIdentity, 0)
	for rows.Next() {
		item, scanErr := scanUserIMIdentity(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *IMCallbackRepository) CreateUserIMIdentityWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.UserIMIdentityCreateRequest,
	now time.Time,
) (model.UserIMIdentity, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.UserIMIdentity{}, fmt.Errorf("begin create user im identity tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	exists, err := rowExistsByID(ctx, tx, `select 1 from users where id = ?`, req.UserID)
	if err != nil {
		return model.UserIMIdentity{}, err
	}
	if !exists {
		return model.UserIMIdentity{}, service.ErrUserNotFound
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into user_im_identities (
			user_id, provider, external_tenant_id, external_user_id,
			display_handle, verified_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?)
	`, req.UserID, req.Provider, req.ExternalTenantID, req.ExternalUserID,
		req.DisplayHandle, actorUserID, nowUTC, nowUTC)
	if err != nil {
		var myErr *mysqldriver.MySQLError
		if errors.As(err, &myErr) && myErr.Number == 1062 {
			return model.UserIMIdentity{}, service.ErrIMIdentityConflict
		}
		return model.UserIMIdentity{}, fmt.Errorf("insert user im identity: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.UserIMIdentity{}, err
	}
	identityID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "imIdentity.id", Operation: model.AuditChangeAdd, After: identityID},
		{Field: "imIdentity.userId", Operation: model.AuditChangeAdd, After: req.UserID},
		{Field: "imIdentity.provider", Operation: model.AuditChangeAdd, After: req.Provider},
		{Field: "imIdentity.externalTenantId", Operation: model.AuditChangeAdd, After: req.ExternalTenantID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "user.im_identity.bound", changes); err != nil {
		return model.UserIMIdentity{}, err
	}

	created, err := scanUserIMIdentity(tx.QueryRowContext(ctx, `
		select i.id, i.user_id, coalesce(u.email, ''), coalesce(u.display_name, ''),
		       i.provider, i.external_tenant_id, i.external_user_id, i.display_handle,
		       i.verified_by_user_id, i.created_at, i.updated_at
		from user_im_identities i
		left join users u on u.id = i.user_id
		where i.id = ?
	`, identityID))
	if err != nil {
		return model.UserIMIdentity{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.UserIMIdentity{}, fmt.Errorf("commit create user im identity tx: %w", err)
	}
	return created, nil
}

func (r *IMCallbackRepository) DeleteUserIMIdentityWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete user im identity tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanUserIMIdentity(tx.QueryRowContext(ctx, `
		select i.id, i.user_id, coalesce(u.email, ''), coalesce(u.display_name, ''),
		       i.provider, i.external_tenant_id, i.external_user_id, i.display_handle,
		       i.verified_by_user_id, i.created_at, i.updated_at
		from user_im_identities i
		left join users u on u.id = i.user_id
		where i.id = ?
		for update of i
	`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrIMIdentityNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from user_im_identities where id = ?`, cur.ID); err != nil {
		return fmt.Errorf("delete user im identity: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "imIdentity.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "imIdentity.userId", Operation: model.AuditChangeRemove, Before: cur.UserID},
		{Field: "imIdentity.provider", Operation: model.AuditChangeRemove, Before: cur.Provider},
		{Field: "imIdentity.externalTenantId", Operation: model.AuditChangeRemove, Before: cur.ExternalTenantID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "user.im_identity.unbound", changes); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *IMCallbackRepository) FindUserIMIdentityByExternal(ctx context.Context, provider, tenantID, externalUserID string) (*model.UserIMIdentity, error) {
	item, err := scanUserIMIdentity(r.db.QueryRowContext(ctx, `
		select i.id, i.user_id, coalesce(u.email, ''), coalesce(u.display_name, ''),
		       i.provider, i.external_tenant_id, i.external_user_id, i.display_handle,
		       i.verified_by_user_id, i.created_at, i.updated_at
		from user_im_identities i
		left join users u on u.id = i.user_id
		where i.provider = ? and i.external_tenant_id = ? and i.external_user_id = ?
	`, provider, tenantID, externalUserID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrIMIdentityNotFound
		}
		return nil, fmt.Errorf("find user im identity: %w", err)
	}
	return &item, nil
}

// RecordIMCallbackNonce atomically claims (callback_config_id, nonce_sha256)
// via INSERT IGNORE. Returns true only on first observation; replays return false.
func (r *IMCallbackRepository) RecordIMCallbackNonce(ctx context.Context, configID uint64, nonceSHA256 [32]byte, expiresAt, now time.Time) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		insert ignore into im_callback_nonces (callback_config_id, nonce_sha256, expires_at, created_at)
		values (?, ?, ?, ?)
	`, configID, nonceSHA256[:], expiresAt.UTC().Truncate(time.Microsecond), now.UTC().Truncate(time.Microsecond))
	if err != nil {
		return false, fmt.Errorf("record im callback nonce: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

func (r *IMCallbackRepository) TouchIMCallbackLastReceived(ctx context.Context, configID uint64, now time.Time) error {
	_, err := r.db.ExecContext(ctx, `
		update im_callback_configs set last_received_at = ? where id = ?
	`, now.UTC().Truncate(time.Microsecond), configID)
	return err
}

// PruneExpiredIMCallbackNonces deletes expired im_callback_nonces in bounded batches.
func (r *IMCallbackRepository) PruneExpiredIMCallbackNonces(ctx context.Context, cutoff time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	for i := 0; i < 10; i++ {
		res, err := r.db.ExecContext(ctx, `delete from im_callback_nonces where expires_at < ? limit 5000`, cutoffUTC)
		if err != nil {
			return fmt.Errorf("prune expired im callback nonces: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil || n < 5000 {
			return err
		}
	}
	return nil
}

func scanIMCallbackConfigRecord(s alertRowScanner) (model.IMCallbackConfigRecord, error) {
	var rec model.IMCallbackConfigRecord
	var (
		verCT, verKeyID sql.NullString
		updatedBy       sql.Null[uint64]
		lastReceived    sql.NullTime
		isActiveInt     int
	)
	if err := s.Scan(
		&rec.ID, &rec.CallbackKey, &rec.Name, &rec.Provider, &rec.ExpectedTenantID,
		&rec.SigningSecretCiphertext, &rec.SigningSecretKeyID,
		&verCT, &verKeyID,
		&isActiveInt, &rec.Version, &rec.CreatedByUserID, &updatedBy,
		&lastReceived, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.IMCallbackConfigRecord{}, err
	}
	rec.HasSigningSecret = rec.SigningSecretCiphertext != ""
	if verCT.Valid && verCT.String != "" {
		rec.VerificationTokenCiphertext = verCT.String
		rec.HasVerificationToken = true
	}
	if verKeyID.Valid {
		rec.VerificationTokenKeyID = verKeyID.String
	}
	rec.IsActive = isActiveInt != 0
	rec.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	rec.LastReceivedAt = nullTimeToPtr(lastReceived)
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, nil
}

func scanUserIMIdentity(s alertRowScanner) (model.UserIMIdentity, error) {
	var item model.UserIMIdentity
	if err := s.Scan(
		&item.ID, &item.UserID, &item.UserEmail, &item.UserDisplayName,
		&item.Provider, &item.ExternalTenantID, &item.ExternalUserID, &item.DisplayHandle,
		&item.VerifiedByUserID, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		return model.UserIMIdentity{}, err
	}
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	return item, nil
}

var _ service.IMCallbackRepository = (*IMCallbackRepository)(nil)
