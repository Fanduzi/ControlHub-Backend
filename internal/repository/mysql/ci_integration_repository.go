package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// CIIntegrationRepository persists ci_integrations with Vault-sealed secrets,
// counts-only rewrap auditing, and atomic CI/CD deployment & change intake.
type CIIntegrationRepository struct {
	db *sql.DB
}

// NewCIIntegrationRepository constructs a MySQL-backed CIIntegrationRepository.
func NewCIIntegrationRepository(db *sql.DB) *CIIntegrationRepository {
	return &CIIntegrationRepository{db: db}
}

const ciIntegrationSelectCols = `
	id, integration_key, name, provider,
	secret_sha256, secret_ciphertext, secret_key_id,
	allowed_environment_id, default_environment_id, default_team_id,
	allowed_source_url_prefix, auto_create_incident_on_failure,
	is_active, version, created_by_user_id, updated_by_user_id,
	last_ingested_at, created_at, updated_at
`

func (r *CIIntegrationRepository) ListCIIntegrations(ctx context.Context) ([]model.CIIntegration, error) {
	rows, err := r.db.QueryContext(ctx, `select `+ciIntegrationSelectCols+` from ci_integrations order by name asc, id asc`)
	if err != nil {
		return nil, fmt.Errorf("list ci integrations: %w", err)
	}
	defer rows.Close()

	items := make([]model.CIIntegration, 0)
	for rows.Next() {
		rec, scanErr := scanCIIntegrationRecord(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec.CIIntegration)
	}
	return items, rows.Err()
}

func (r *CIIntegrationRepository) GetCIIntegrationByID(ctx context.Context, id uint64) (*model.CIIntegrationRecord, error) {
	rec, err := scanCIIntegrationRecord(r.db.QueryRowContext(ctx, `select `+ciIntegrationSelectCols+` from ci_integrations where id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrCIIntegrationNotFound
		}
		return nil, fmt.Errorf("get ci integration by id: %w", err)
	}
	return &rec, nil
}

func (r *CIIntegrationRepository) GetCIIntegrationByKey(ctx context.Context, integrationKey string) (*model.CIIntegrationRecord, error) {
	rec, err := scanCIIntegrationRecord(r.db.QueryRowContext(ctx, `select `+ciIntegrationSelectCols+` from ci_integrations where integration_key = ?`, integrationKey))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrCIIntegrationNotFound
		}
		return nil, fmt.Errorf("get ci integration by key: %w", err)
	}
	return &rec, nil
}

func (r *CIIntegrationRepository) CreateCIIntegrationWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.CIIntegrationRecord,
	now time.Time,
) (model.CIIntegration, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.CIIntegration{}, fmt.Errorf("begin create ci integration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := validateCIIntegrationRefsTx(ctx, tx, rec.AllowedEnvironmentID, rec.DefaultEnvironmentID, rec.DefaultTeamID); err != nil {
		return model.CIIntegration{}, err
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into ci_integrations (
			integration_key, name, provider,
			secret_sha256, secret_ciphertext, secret_key_id,
			allowed_environment_id, default_environment_id, default_team_id,
			allowed_source_url_prefix, auto_create_incident_on_failure,
			is_active, version, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
	`, rec.IntegrationKey, rec.Name, rec.Provider,
		rec.SecretSHA256[:], rec.SecretCiphertext, rec.SecretKeyID,
		nullableUint64Ptr(rec.AllowedEnvironmentID), nullableUint64Ptr(rec.DefaultEnvironmentID), nullableUint64Ptr(rec.DefaultTeamID),
		nullableStringPtr(rec.AllowedSourceURLPrefix), boolToTinyInt(rec.AutoCreateIncidentOnFailure),
		boolToTinyInt(rec.IsActive), actorUserID, nowUTC, nowUTC)
	if err != nil {
		return model.CIIntegration{}, fmt.Errorf("insert ci integration: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.CIIntegration{}, err
	}
	intID := uint64(id64)

	changes := []model.AuditChange{
		{Field: "ciIntegration.id", Operation: model.AuditChangeAdd, After: intID},
		{Field: "ciIntegration.name", Operation: model.AuditChangeAdd, After: rec.Name},
		{Field: "ciIntegration.provider", Operation: model.AuditChangeAdd, After: rec.Provider},
		{Field: "ciIntegration.allowedEnvironmentId", Operation: model.AuditChangeAdd, After: rec.AllowedEnvironmentID},
		{Field: "ciIntegration.autoCreateIncidentOnFailure", Operation: model.AuditChangeAdd, After: rec.AutoCreateIncidentOnFailure},
		{Field: "ciIntegration.isActive", Operation: model.AuditChangeAdd, After: rec.IsActive},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "ci_integration.created", changes); err != nil {
		return model.CIIntegration{}, err
	}

	created, err := scanCIIntegrationRecord(tx.QueryRowContext(ctx, `select `+ciIntegrationSelectCols+` from ci_integrations where id = ?`, intID))
	if err != nil {
		return model.CIIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.CIIntegration{}, fmt.Errorf("commit create ci integration tx: %w", err)
	}
	return created.CIIntegration, nil
}

func (r *CIIntegrationRepository) UpdateCIIntegrationWithAudit(
	ctx context.Context,
	actorUserID uint64,
	id uint64,
	req model.CIIntegrationUpdateRequest,
	now time.Time,
) (model.CIIntegration, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.CIIntegration{}, fmt.Errorf("begin update ci integration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanCIIntegrationRecord(tx.QueryRowContext(ctx, `select `+ciIntegrationSelectCols+` from ci_integrations where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.CIIntegration{}, service.ErrCIIntegrationNotFound
		}
		return model.CIIntegration{}, err
	}
	if req.ExpectedVersion != nil && cur.Version != *req.ExpectedVersion {
		return model.CIIntegration{}, service.ErrCIIntegrationVersionConflict
	}

	next := cur.CIIntegration
	if req.Name != nil {
		next.Name = *req.Name
	}
	if req.AllowedEnvironmentIDSet {
		next.AllowedEnvironmentID = req.AllowedEnvironmentID
	}
	if req.DefaultEnvironmentIDSet {
		next.DefaultEnvironmentID = req.DefaultEnvironmentID
	}
	if req.DefaultTeamIDSet {
		next.DefaultTeamID = req.DefaultTeamID
	}
	if req.AllowedSourceURLPrefixSet {
		next.AllowedSourceURLPrefix = req.AllowedSourceURLPrefix
	}
	if req.AutoCreateIncidentOnFailure != nil {
		next.AutoCreateIncidentOnFailure = *req.AutoCreateIncidentOnFailure
	}
	if req.IsActive != nil {
		next.IsActive = *req.IsActive
	}

	if err := validateCIIntegrationRefsTx(ctx, tx, next.AllowedEnvironmentID, next.DefaultEnvironmentID, next.DefaultTeamID); err != nil {
		return model.CIIntegration{}, err
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	if _, err := tx.ExecContext(ctx, `
		update ci_integrations
		set name = ?, allowed_environment_id = ?, default_environment_id = ?, default_team_id = ?,
		    allowed_source_url_prefix = ?, auto_create_incident_on_failure = ?,
		    is_active = ?, version = version + 1, updated_by_user_id = ?, updated_at = ?
		where id = ?
	`, next.Name, nullableUint64Ptr(next.AllowedEnvironmentID), nullableUint64Ptr(next.DefaultEnvironmentID),
		nullableUint64Ptr(next.DefaultTeamID), nullableStringPtr(next.AllowedSourceURLPrefix),
		boolToTinyInt(next.AutoCreateIncidentOnFailure), boolToTinyInt(next.IsActive), actorUserID, nowUTC, cur.ID); err != nil {
		return model.CIIntegration{}, fmt.Errorf("update ci integration: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "ciIntegration.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "ciIntegration.name", Operation: model.AuditChangeUpdate, Before: cur.Name, After: next.Name},
		{Field: "ciIntegration.isActive", Operation: model.AuditChangeUpdate, Before: cur.IsActive, After: next.IsActive},
		{Field: "ciIntegration.autoCreateIncidentOnFailure", Operation: model.AuditChangeUpdate, Before: cur.AutoCreateIncidentOnFailure, After: next.AutoCreateIncidentOnFailure},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "ci_integration.updated", changes); err != nil {
		return model.CIIntegration{}, err
	}

	updated, err := scanCIIntegrationRecord(tx.QueryRowContext(ctx, `select `+ciIntegrationSelectCols+` from ci_integrations where id = ?`, cur.ID))
	if err != nil {
		return model.CIIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.CIIntegration{}, fmt.Errorf("commit update ci integration tx: %w", err)
	}
	return updated.CIIntegration, nil
}

func (r *CIIntegrationRepository) DeleteCIIntegrationWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete ci integration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanCIIntegrationRecord(tx.QueryRowContext(ctx, `select `+ciIntegrationSelectCols+` from ci_integrations where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrCIIntegrationNotFound
		}
		return err
	}
	var hasDeployments bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from service_deployments where actor_ci_integration_id = ? limit 1)`, cur.ID).Scan(&hasDeployments); err != nil {
		return fmt.Errorf("check ci integration deployments: %w", err)
	}
	if hasDeployments {
		return service.ErrCIIntegrationInUse
	}
	if _, err := tx.ExecContext(ctx, `delete from ci_integrations where id = ?`, cur.ID); err != nil {
		var me *mysqldriver.MySQLError
		if errors.As(err, &me) && me.Number == 1451 {
			return service.ErrCIIntegrationInUse
		}
		return fmt.Errorf("delete ci integration: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "ciIntegration.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "ciIntegration.name", Operation: model.AuditChangeRemove, Before: cur.Name},
		{Field: "ciIntegration.provider", Operation: model.AuditChangeRemove, Before: cur.Provider},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "ci_integration.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// RewrapCIIntegrationSecretsWithAudit re-encrypts legacy-keyed ci_integrations
// ciphertexts onto primaryKeyID and writes a counts-only audit event.
func (r *CIIntegrationRepository) RewrapCIIntegrationSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(row service.CIIntegrationRewrapRow) (secretCT, secretKeyID string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("begin ci integration vault rewrap tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select id, integration_key, secret_ciphertext, secret_key_id
		from ci_integrations
		order by id asc
		for update
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("lock ci integration secrets for rewrap: %w", err)
	}
	var items []service.CIIntegrationRewrapRow
	for rows.Next() {
		var row service.CIIntegrationRewrapRow
		if scanErr := rows.Scan(&row.ID, &row.IntegrationKey, &row.SecretCiphertext, &row.SecretKeyID); scanErr != nil {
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
		if _, err := tx.ExecContext(ctx, `
			update ci_integrations
			set secret_ciphertext = ?, secret_key_id = ?, updated_at = now(6)
			where id = ?
		`, newCT, newKeyID, it.ID); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped ci integration %d: %w", it.ID, err)
		}
		res.RewrappedCount++
	}

	if actorUserID > 0 || res.RewrappedCount > 0 {
		changes := []model.AuditChange{
			{Field: "ciIntegration.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "ciIntegration.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "ciIntegration.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "ciIntegration.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "ci_integration.vault_rewrapped", changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("commit ci integration vault rewrap tx: %w", err)
	}
	return res, nil
}

func validateCIIntegrationRefsTx(ctx context.Context, tx *sql.Tx, allowedEnvID, defaultEnvID, defaultTeamID *uint64) error {
	if allowedEnvID != nil {
		ok, err := rowExistsByID(ctx, tx, `select 1 from environments where id = ?`, *allowedEnvID)
		if err != nil {
			return err
		}
		if !ok {
			return service.ErrEnvironmentNotFound
		}
	}
	if defaultEnvID != nil {
		ok, err := rowExistsByID(ctx, tx, `select 1 from environments where id = ?`, *defaultEnvID)
		if err != nil {
			return err
		}
		if !ok {
			return service.ErrEnvironmentNotFound
		}
	}
	if defaultTeamID != nil {
		ok, err := rowExistsByID(ctx, tx, `select 1 from teams where id = ? and archived_at is null`, *defaultTeamID)
		if err != nil {
			return err
		}
		if !ok {
			return service.ErrTeamNotFound
		}
	}
	return nil
}

func scanCIIntegrationRecord(s alertRowScanner) (model.CIIntegrationRecord, error) {
	var rec model.CIIntegrationRecord
	var (
		secretHash                      []byte
		allowedEnv, defaultEnv, defTeam sql.Null[uint64]
		allowedPrefix                   sql.NullString
		autoIncInt, isActiveInt         int
		updatedBy                       sql.Null[uint64]
		lastIngested                    sql.NullTime
	)
	if err := s.Scan(
		&rec.ID, &rec.IntegrationKey, &rec.Name, &rec.Provider,
		&secretHash, &rec.SecretCiphertext, &rec.SecretKeyID,
		&allowedEnv, &defaultEnv, &defTeam,
		&allowedPrefix, &autoIncInt,
		&isActiveInt, &rec.Version, &rec.CreatedByUserID, &updatedBy,
		&lastIngested, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.CIIntegrationRecord{}, err
	}
	if len(secretHash) == 32 {
		copy(rec.SecretSHA256[:], secretHash)
	}
	rec.AllowedEnvironmentID = nullUint64ToPtr(allowedEnv)
	rec.DefaultEnvironmentID = nullUint64ToPtr(defaultEnv)
	rec.DefaultTeamID = nullUint64ToPtr(defTeam)
	rec.AllowedSourceURLPrefix = nullStringToPtr(allowedPrefix)
	rec.AutoCreateIncidentOnFailure = autoIncInt != 0
	rec.IsActive = isActiveInt != 0
	rec.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	rec.LastIngestedAt = nullTimeToPtr(lastIngested)
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, nil
}

var _ service.CIIntegrationRepository = (*CIIntegrationRepository)(nil)
