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
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

// GitOpsSQLRepository persists Vault #10 gitops_sql_integrations, anti-replay
// gitops_sql_deliveries, and immutable gitops_sql_revisions awaiting adoption.
type GitOpsSQLRepository struct {
	db *sql.DB
}

// NewGitOpsSQLRepository constructs a MySQL-backed GitOpsSQLRepository.
func NewGitOpsSQLRepository(db *sql.DB) *GitOpsSQLRepository {
	return &GitOpsSQLRepository{db: db}
}

const gitOpsIntegrationSelectCols = `
	id, name, integration_key, provider, repo_full_name, sql_path_prefix,
	default_pipeline_id, default_team_id, secret_sha256, secret_ciphertext, secret_key_id,
	status_token_ciphertext, status_token_key_id, allowed_status_api_base_url,
	enabled, version, created_by_user_id, rotated_at, created_at, updated_at
`

func scanGitOpsIntegrationRecord(row interface{ Scan(...any) error }) (model.GitOpsSQLIntegrationRecord, error) {
	var (
		rec             model.GitOpsSQLIntegrationRecord
		defaultPipe     sql.Null[uint64]
		tokCT, tokKeyID sql.NullString
		baseURL         sql.NullString
		enabledInt      int
	)
	if err := row.Scan(
		&rec.ID, &rec.Name, &rec.IntegrationKey, &rec.Provider, &rec.RepoFullName, &rec.SQLPathPrefix,
		&defaultPipe, &rec.DefaultTeamID, &rec.SecretSHA256, &rec.SecretCiphertext, &rec.SecretKeyID,
		&tokCT, &tokKeyID, &baseURL,
		&enabledInt, &rec.Version, &rec.CreatedByUserID, &rec.RotatedAt, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.GitOpsSQLIntegrationRecord{}, err
	}
	rec.WebhookPath = "/api/v1/gitops-sql-webhooks/" + rec.IntegrationKey
	rec.DefaultPipelineID = nullUint64ToPtr(defaultPipe)
	if tokCT.Valid && tokCT.String != "" {
		s := tokCT.String
		rec.StatusTokenCiphertext = &s
		rec.HasStatusToken = true
	}
	if tokKeyID.Valid {
		rec.StatusTokenKeyID = tokKeyID.String
	}
	rec.AllowedStatusAPIBaseURL = nullStringToPtr(baseURL)
	rec.Enabled = enabledInt != 0
	return rec, nil
}

func (r *GitOpsSQLRepository) ListGitOpsSQLIntegrations(ctx context.Context) ([]model.GitOpsSQLIntegration, error) {
	rows, err := r.db.QueryContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations order by id asc`)
	if err != nil {
		return nil, fmt.Errorf("list gitops sql integrations: %w", err)
	}
	defer rows.Close()
	out := make([]model.GitOpsSQLIntegration, 0)
	for rows.Next() {
		rec, sErr := scanGitOpsIntegrationRecord(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, rec.GitOpsSQLIntegration)
	}
	return out, rows.Err()
}

func (r *GitOpsSQLRepository) GetGitOpsSQLIntegrationByID(ctx context.Context, id uint64) (*model.GitOpsSQLIntegrationRecord, error) {
	rec, err := scanGitOpsIntegrationRecord(r.db.QueryRowContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations where id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrGitOpsIntegrationNotFound
		}
		return nil, err
	}
	return &rec, nil
}

func (r *GitOpsSQLRepository) GetGitOpsSQLIntegrationByKey(ctx context.Context, key string) (*model.GitOpsSQLIntegrationRecord, error) {
	rec, err := scanGitOpsIntegrationRecord(r.db.QueryRowContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations where integration_key = ?`, key))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrGitOpsIntegrationNotFound
		}
		return nil, err
	}
	return &rec, nil
}

func (r *GitOpsSQLRepository) CreateGitOpsSQLIntegrationWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.GitOpsSQLIntegrationRecord,
	now time.Time,
) (model.GitOpsSQLIntegration, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Verify owning team and optional default pipeline exist and belong together.
	var teamExists int
	if err := tx.QueryRowContext(ctx, `select 1 from teams where id = ? and archived_at is null`, rec.DefaultTeamID).Scan(&teamExists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: defaultTeamId %d not found", service.ErrValidationFailed, rec.DefaultTeamID)
		}
		return model.GitOpsSQLIntegration{}, err
	}
	if rec.DefaultPipelineID != nil {
		var pipeTeam uint64
		if err := tx.QueryRowContext(ctx, `select owning_team_id from sql_rollout_pipelines where id = ?`, *rec.DefaultPipelineID).Scan(&pipeTeam); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: defaultPipelineId %d not found", service.ErrValidationFailed, *rec.DefaultPipelineID)
			}
			return model.GitOpsSQLIntegration{}, err
		}
		if pipeTeam != rec.DefaultTeamID {
			return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: defaultPipelineId must belong to defaultTeamId", service.ErrValidationFailed)
		}
	}

	var tokCTArg, tokKeyArg any
	if rec.StatusTokenCiphertext != nil && *rec.StatusTokenCiphertext != "" {
		tokCTArg = *rec.StatusTokenCiphertext
		tokKeyArg = rec.StatusTokenKeyID
	}
	nowStr := formatMySQLUTC(now)
	res, err := tx.ExecContext(ctx, `
		insert into gitops_sql_integrations (
			name, integration_key, provider, repo_full_name, sql_path_prefix,
			default_pipeline_id, default_team_id, secret_sha256, secret_ciphertext, secret_key_id,
			status_token_ciphertext, status_token_key_id, allowed_status_api_base_url,
			enabled, version, created_by_user_id, rotated_at, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
	`, rec.Name, rec.IntegrationKey, rec.Provider, rec.RepoFullName, rec.SQLPathPrefix,
		nullableUint64Ptr(rec.DefaultPipelineID), rec.DefaultTeamID, rec.SecretSHA256, rec.SecretCiphertext, rec.SecretKeyID,
		tokCTArg, tokKeyArg, nullableStringPtr(rec.AllowedStatusAPIBaseURL),
		boolToTinyInt(rec.Enabled), actorUserID, nowStr, nowStr, nowStr)
	if err != nil {
		if isDuplicateKey(err) {
			return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationConflict
		}
		return model.GitOpsSQLIntegration{}, fmt.Errorf("insert gitops sql integration: %w", err)
	}
	id64, _ := res.LastInsertId()
	created, err := scanGitOpsIntegrationRecord(tx.QueryRowContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations where id = ?`, uint64(id64)))
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	changes := []model.AuditChange{
		{Field: "gitops.integrationId", Operation: model.AuditChangeAdd, After: created.ID},
		{Field: "gitops.provider", Operation: model.AuditChangeAdd, After: created.Provider},
		{Field: "gitops.repoFullName", Operation: model.AuditChangeAdd, After: created.RepoFullName},
		{Field: "gitops.defaultTeamId", Operation: model.AuditChangeAdd, After: created.DefaultTeamID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "gitops.sql_integration.created", changes); err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	return created.GitOpsSQLIntegration, nil
}

func (r *GitOpsSQLRepository) UpdateGitOpsSQLIntegrationWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	req model.GitOpsSQLIntegrationUpdateRequest,
	newStatusTokenCT *string,
	newStatusTokenKeyID *string,
	now time.Time,
) (model.GitOpsSQLIntegration, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanGitOpsIntegrationRecord(tx.QueryRowContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationNotFound
		}
		return model.GitOpsSQLIntegration{}, err
	}
	if cur.Version != req.ExpectedVersion {
		return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationConflict
	}

	name := cur.Name
	if req.Name != nil {
		name = strings.TrimSpace(*req.Name)
	}
	repoFull := cur.RepoFullName
	if req.RepoFullName != nil {
		repoFull = *req.RepoFullName
	}
	prefix := cur.SQLPathPrefix
	if req.SQLPathPrefix != nil {
		prefix = *req.SQLPathPrefix
	}
	pipeID := cur.DefaultPipelineID
	if req.ClearDefaultPipeline {
		pipeID = nil
	} else if req.DefaultPipelineID != nil {
		var pipeTeam uint64
		if pErr := tx.QueryRowContext(ctx, `select owning_team_id from sql_rollout_pipelines where id = ?`, *req.DefaultPipelineID).Scan(&pipeTeam); pErr != nil {
			if errors.Is(pErr, sql.ErrNoRows) {
				return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: defaultPipelineId not found", service.ErrValidationFailed)
			}
			return model.GitOpsSQLIntegration{}, pErr
		}
		if pipeTeam != cur.DefaultTeamID {
			return model.GitOpsSQLIntegration{}, fmt.Errorf("%w: defaultPipelineId must belong to defaultTeamId", service.ErrValidationFailed)
		}
		p := *req.DefaultPipelineID
		pipeID = &p
	}

	var tokCTArg, tokKeyArg any
	if cur.StatusTokenCiphertext != nil && *cur.StatusTokenCiphertext != "" {
		tokCTArg = *cur.StatusTokenCiphertext
		tokKeyArg = cur.StatusTokenKeyID
	}
	if req.ClearStatusToken {
		tokCTArg = nil
		tokKeyArg = nil
	} else if newStatusTokenCT != nil && newStatusTokenKeyID != nil {
		tokCTArg = *newStatusTokenCT
		tokKeyArg = *newStatusTokenKeyID
	}

	baseURL := cur.AllowedStatusAPIBaseURL
	if req.ClearStatusAPIBaseURL {
		baseURL = nil
	} else if req.AllowedStatusAPIBaseURL != nil {
		u := *req.AllowedStatusAPIBaseURL
		if u == "" {
			baseURL = nil
		} else {
			baseURL = &u
		}
	}

	enabled := cur.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	nowStr := formatMySQLUTC(now)
	res, err := tx.ExecContext(ctx, `
		update gitops_sql_integrations
		set name = ?, repo_full_name = ?, sql_path_prefix = ?,
		    default_pipeline_id = ?, status_token_ciphertext = ?, status_token_key_id = ?,
		    allowed_status_api_base_url = ?, enabled = ?,
		    version = version + 1, updated_at = ?
		where id = ? and version = ?
	`, name, repoFull, prefix,
		nullableUint64Ptr(pipeID), tokCTArg, tokKeyArg,
		nullableStringPtr(baseURL), boolToTinyInt(enabled),
		nowStr, id, req.ExpectedVersion)
	if err != nil {
		if isDuplicateKey(err) {
			return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationConflict
		}
		return model.GitOpsSQLIntegration{}, err
	}
	if aff, _ := res.RowsAffected(); aff != 1 {
		return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationConflict
	}

	updated, err := scanGitOpsIntegrationRecord(tx.QueryRowContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations where id = ?`, id))
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	changes := []model.AuditChange{
		{Field: "gitops.integrationId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "gitops.enabled", Operation: model.AuditChangeUpdate, Before: cur.Enabled, After: updated.Enabled},
		{Field: "gitops.version", Operation: model.AuditChangeUpdate, Before: cur.Version, After: updated.Version},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "gitops.sql_integration.updated", changes); err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	return updated.GitOpsSQLIntegration, nil
}

func (r *GitOpsSQLRepository) RotateGitOpsSQLSecretWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	expectedVersion uint32,
	secretSHA256, secretCT, secretKeyID string,
	now time.Time,
) (model.GitOpsSQLIntegration, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanGitOpsIntegrationRecord(tx.QueryRowContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations where id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationNotFound
		}
		return model.GitOpsSQLIntegration{}, err
	}
	if cur.Version != expectedVersion {
		return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationConflict
	}
	nowStr := formatMySQLUTC(now)
	res, err := tx.ExecContext(ctx, `
		update gitops_sql_integrations
		set secret_sha256 = ?, secret_ciphertext = ?, secret_key_id = ?,
		    rotated_at = ?, version = version + 1, updated_at = ?
		where id = ? and version = ?
	`, secretSHA256, secretCT, secretKeyID, nowStr, nowStr, id, expectedVersion)
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	if aff, _ := res.RowsAffected(); aff != 1 {
		return model.GitOpsSQLIntegration{}, service.ErrGitOpsIntegrationConflict
	}
	updated, err := scanGitOpsIntegrationRecord(tx.QueryRowContext(ctx, `select `+gitOpsIntegrationSelectCols+` from gitops_sql_integrations where id = ?`, id))
	if err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	changes := []model.AuditChange{
		{Field: "gitops.integrationId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "gitops.secretKeyId", Operation: model.AuditChangeUpdate, After: secretKeyID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "gitops.sql_integration.secret_rotated", changes); err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GitOpsSQLIntegration{}, err
	}
	return updated.GitOpsSQLIntegration, nil
}

func (r *GitOpsSQLRepository) DeleteGitOpsSQLIntegrationWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `select 1 from gitops_sql_integrations where id = ? for update`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrGitOpsIntegrationNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from gitops_sql_integrations where id = ?`, id); err != nil {
		if isMySQLForeignKeyError(err) {
			return service.ErrGitOpsIntegrationInUse
		}
		return err
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "gitops.sql_integration.deleted", []model.AuditChange{
		{Field: "gitops.integrationId", Operation: model.AuditChangeRemove, Before: id},
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *GitOpsSQLRepository) RewrapGitOpsSQLSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(row service.GitOpsSQLRewrapRow) (secCT, secKeyID, tokCT, tokKeyID string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, integration_key, secret_ciphertext, secret_key_id,
		       coalesce(status_token_ciphertext, ''), coalesce(status_token_key_id, '')
		from gitops_sql_integrations
		order by id asc
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("list gitops_sql_integrations for rewrap: %w", err)
	}
	var list []service.GitOpsSQLRewrapRow
	for rows.Next() {
		var row service.GitOpsSQLRewrapRow
		if sErr := rows.Scan(&row.ID, &row.IntegrationKey, &row.SecretCiphertext, &row.SecretKeyID, &row.StatusTokenCiphertext, &row.StatusTokenKeyID); sErr != nil {
			_ = rows.Close()
			return model.QueryCredentialSecretRewrapResult{}, sErr
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("iterate gitops_sql_integrations for rewrap: %w", err)
	}
	_ = rows.Close()

	res := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(list),
	}
	for _, row := range list {
		newSecCT, newSecKey, newTokCT, newTokKey, changed, rErr := rewrapFn(row)
		if rErr != nil {
			return model.QueryCredentialSecretRewrapResult{}, rErr
		}
		if !changed {
			res.SkippedCount++
			continue
		}
		var newTokCTArg, newTokKeyArg any
		if newTokCT != "" {
			newTokCTArg = newTokCT
			newTokKeyArg = newTokKey
		}
		// Lock-free byte-exact CAS ensuring concurrent updates or rotations are never clobbered.
		upd, uErr := r.db.ExecContext(ctx, `
			update gitops_sql_integrations
			set secret_ciphertext = ?, secret_key_id = ?,
			    status_token_ciphertext = ?, status_token_key_id = ?,
			    updated_at = utc_timestamp(6)
			where id = ?
			  and secret_ciphertext collate utf8mb4_0900_bin = ?
			  and coalesce(status_token_ciphertext, '') collate utf8mb4_0900_bin = ?
		`, newSecCT, newSecKey, newTokCTArg, newTokKeyArg, row.ID, row.SecretCiphertext, row.StatusTokenCiphertext)
		if uErr != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("cas rewrap gitops_sql_integrations %d: %w", row.ID, uErr)
		}
		if aff, _ := upd.RowsAffected(); aff == 1 {
			res.RewrappedCount++
		} else {
			res.SkippedCount++
		}
	}
	if actorUserID > 0 || res.RewrappedCount > 0 {
		if err := insertStandaloneVaultAudit(ctx, r.db, actorUserID, "gitops.sql_integration.secrets_rewrapped", []model.AuditChange{
			{Field: "vault.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "vault.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "vault.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "vault.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	return res, nil
}

const gitOpsRevisionSelectCols = `
	r.id, r.revision_key, r.integration_id, r.owning_team_id, r.default_pipeline_id,
	r.status, r.git_repo, r.git_branch, r.git_commit_sha, r.git_pr_number, r.git_pr_url,
	r.git_file_path, r.sql_dialect, r.sql_text, r.sql_sha256,
	r.lint_summary_json, r.external_audit_json, r.status_writeback_state,
	run.id, r.adopted_by_user_id, r.adopted_at, r.version, r.created_at, r.updated_at
`

const gitOpsRevisionBaseFrom = `
	from gitops_sql_revisions r
	left join sql_rollout_runs run on run.gitops_revision_id = r.id
`

func scanGitOpsRevision(row interface{ Scan(...any) error }, includeSQL bool) (model.GitOpsSQLRevision, error) {
	var (
		rev                  model.GitOpsSQLRevision
		defPipe, runID, byID sql.Null[uint64]
		prNum                sql.Null[uint32]
		prURL                sql.NullString
		sqlText              string
		lintRaw              []byte
		extRaw               sql.NullString
		adoptedAt            sql.NullTime
	)
	if err := row.Scan(
		&rev.ID, &rev.RevisionKey, &rev.IntegrationID, &rev.OwningTeamID, &defPipe,
		&rev.Status, &rev.GitRepo, &rev.GitBranch, &rev.GitCommitSHA, &prNum, &prURL,
		&rev.GitFilePath, &rev.SQLDialect, &sqlText, &rev.SQLSHA256,
		&lintRaw, &extRaw, &rev.StatusWritebackState,
		&runID, &byID, &adoptedAt, &rev.Version, &rev.CreatedAt, &rev.UpdatedAt,
	); err != nil {
		return model.GitOpsSQLRevision{}, err
	}
	rev.DefaultPipelineID = nullUint64ToPtr(defPipe)
	if prNum.Valid {
		v := prNum.V
		rev.GitPRNumber = &v
	}
	rev.GitPRURL = nullStringToPtr(prURL)
	if includeSQL {
		rev.SQLText = sqlText
	}
	if len(lintRaw) > 0 {
		_ = json.Unmarshal(lintRaw, &rev.LintSummary)
	}
	if extRaw.Valid && strings.TrimSpace(extRaw.String) != "" {
		var ext model.SQLExecExternalAudit
		if json.Unmarshal([]byte(extRaw.String), &ext) == nil {
			rev.ExternalAudit = &ext
		}
	}
	rev.AdoptedRolloutRunID = nullUint64ToPtr(runID)
	rev.AdoptedByUserID = nullUint64ToPtr(byID)
	if adoptedAt.Valid {
		t := adoptedAt.Time.UTC()
		rev.AdoptedAt = &t
	}
	return rev, nil
}

func (r *GitOpsSQLRepository) IngestGitOpsWebhookTx(ctx context.Context, in service.GitOpsSQLIngestInput) (model.GitOpsSQLRevision, bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	// 0. Serialize concurrent deliveries for the same integration under InnoDB
	// row lock before checking deliveries, inserting a new revision, and
	// superseding prior pending_adoption rows for the same (branch, path).
	var lockedIntegrationID uint64
	if err := tx.QueryRowContext(ctx, `
		select id
		from gitops_sql_integrations
		where id = ?
		for update
	`, in.Integration.ID).Scan(&lockedIntegrationID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.GitOpsSQLRevision{}, false, service.ErrGitOpsIntegrationNotFound
		}
		return model.GitOpsSQLRevision{}, false, fmt.Errorf("lock gitops integration for ingest: %w", err)
	}

	// 1. Anti-replay delivery check (INSERT FIRST or SELECT FOR UPDATE).
	var (
		existingPayloadSHA string
		existingRevID      sql.Null[uint64]
	)
	err = tx.QueryRowContext(ctx, `
		select payload_sha256, revision_id
		from gitops_sql_deliveries
		where integration_id = ? and delivery_id = ?
		for update
	`, in.Integration.ID, in.DeliveryID).Scan(&existingPayloadSHA, &existingRevID)
	if err == nil {
		if !strings.EqualFold(existingPayloadSHA, in.PayloadSHA256) {
			return model.GitOpsSQLRevision{}, false, service.ErrGitOpsWebhookDeliveryConflict
		}
		if existingRevID.Valid {
			rev, rErr := scanGitOpsRevision(tx.QueryRowContext(ctx, `select `+gitOpsRevisionSelectCols+gitOpsRevisionBaseFrom+` where r.id = ?`, existingRevID.V), false)
			if rErr != nil {
				return model.GitOpsSQLRevision{}, false, rErr
			}
			_ = tx.Commit()
			return rev, true, nil
		}
		return model.GitOpsSQLRevision{}, false, service.ErrGitOpsWebhookDeliveryConflict
	} else if !errors.Is(err, sql.ErrNoRows) {
		return model.GitOpsSQLRevision{}, false, err
	}

	lintBytes, err := json.Marshal(in.LintSummary)
	if err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}
	var extArg any
	if in.ExternalAudit != nil {
		b, mErr := json.Marshal(in.ExternalAudit)
		if mErr != nil {
			return model.GitOpsSQLRevision{}, false, mErr
		}
		extArg = string(b)
	}
	var prNumArg any
	if in.Payload.PRNumber != nil {
		prNumArg = *in.Payload.PRNumber
	}

	nowStr := formatMySQLUTC(in.Now)
	tmpKey := newTempEntityKey("TMPGSR")
	res, err := tx.ExecContext(ctx, `
		insert into gitops_sql_revisions (
			revision_key, integration_id, owning_team_id, default_pipeline_id,
			status, git_repo, git_branch, git_commit_sha, git_pr_number, git_pr_url,
			git_file_path, sql_dialect, sql_text, sql_sha256,
			lint_summary_json, external_audit_json, status_writeback_state,
			version, created_at, updated_at
		) values (?, ?, ?, ?, 'pending_adoption', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'skipped', 1, ?, ?)
	`, tmpKey, in.Integration.ID, in.Integration.DefaultTeamID, nullableUint64Ptr(in.Integration.DefaultPipelineID),
		in.Payload.RepoFullName, in.Payload.Branch, in.Payload.CommitSHA, prNumArg, nullableStringPtr(in.Payload.PRURL),
		in.Payload.FilePath, in.Payload.SQLDialect, in.Payload.SQL, in.SQLSHA256,
		string(lintBytes), extArg, nowStr, nowStr)
	if err != nil {
		return model.GitOpsSQLRevision{}, false, fmt.Errorf("insert gitops sql revision: %w", err)
	}
	revID64, _ := res.LastInsertId()
	revID := uint64(revID64)
	revKey := fmt.Sprintf("GSR-%06d", revID)

	// Mark prior pending_adoption revisions for the same exact case-sensitive
	// Git (integration_id, git_branch, git_file_path) and a different commit SHA
	// as superseded so operators cannot accidentally adopt stale PR commits.
	if _, err := tx.ExecContext(ctx, `
		update gitops_sql_revisions
		set status = 'superseded', version = version + 1, updated_at = ?
		where integration_id = ?
		  and cast(git_branch as binary) = cast(? as binary)
		  and cast(git_file_path as binary) = cast(? as binary)
		  and status = 'pending_adoption'
		  and git_commit_sha <> ?
		  and id <> ?
	`, nowStr, in.Integration.ID, in.Payload.Branch, in.Payload.FilePath, in.Payload.CommitSHA, revID); err != nil {
		return model.GitOpsSQLRevision{}, false, fmt.Errorf("supersede prior pending gitops sql revisions: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `update gitops_sql_revisions set revision_key = ? where id = ?`, revKey, revID); err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}

	if _, err := tx.ExecContext(ctx, `
		insert into gitops_sql_deliveries (
			integration_id, delivery_id, payload_sha256, revision_id,
			outcome, git_commit_sha, git_pr_number, created_at
		) values (?, ?, ?, ?, 'ingested', ?, ?, ?)
	`, in.Integration.ID, in.DeliveryID, in.PayloadSHA256, revID, in.Payload.CommitSHA, prNumArg, nowStr); err != nil {
		if isDuplicateKey(err) {
			// Concurrent delivery won uk_gsd_integration_delivery: roll back our losing
			// revision insert and inspect the committed winning delivery. Identical payload
			// bytes return an idempotent duplicate receipt; differing bytes return 409 conflict.
			_ = tx.Rollback()
			return r.resolveConcurrentDeliveryWinner(ctx, in.Integration.ID, in.DeliveryID, in.PayloadSHA256)
		}
		return model.GitOpsSQLRevision{}, false, fmt.Errorf("insert gitops delivery: %w", err)
	}

	// Enqueue sanitized outbox event gitops.sql_pr.ingested (zero raw SQL!).
	teamID := in.Integration.DefaultTeamID
	title := fmt.Sprintf("%s %s@%s", in.Payload.RepoFullName, in.Payload.FilePath, in.Payload.CommitSHA[:8])
	payloadJSON, err := outbox.MarshalSanitizedGovernancePayload(outbox.GovernancePayloadInput{
		EventType:   model.WebhookEventGitOpsSQLPRIngested,
		OccurredAt:  in.Now,
		EntityType:  "gitops_sql_revision",
		EntityID:    revID,
		EntityKey:   revKey,
		Title:       title,
		Status:      model.GitOpsSQLRevisionPendingAdoption,
		ConsolePath: fmt.Sprintf("/settings/gitops-sql?revisionId=%d", revID),
	})
	if err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}
	dedupeKey := fmt.Sprintf("gitops_rev:%d:ingested:v1", revID)
	if err := insertOutboxEventWithTypeTx(ctx, tx, "gitops_sql_revision", model.WebhookEventGitOpsSQLPRIngested, revID, 1, dedupeKey, &teamID, payloadJSON); err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}

	rev, err := scanGitOpsRevision(tx.QueryRowContext(ctx, `select `+gitOpsRevisionSelectCols+gitOpsRevisionBaseFrom+` where r.id = ?`, revID), true)
	if err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}
	return rev, false, nil
}

func (r *GitOpsSQLRepository) resolveConcurrentDeliveryWinner(
	ctx context.Context,
	integrationID uint64,
	deliveryID string,
	payloadSHA256 string,
) (model.GitOpsSQLRevision, bool, error) {
	var (
		winPayloadSHA string
		winRevID      sql.Null[uint64]
	)
	if err := r.db.QueryRowContext(ctx, `
		select payload_sha256, revision_id
		from gitops_sql_deliveries
		where integration_id = ? and delivery_id = ?
	`, integrationID, deliveryID).Scan(&winPayloadSHA, &winRevID); err != nil {
		return model.GitOpsSQLRevision{}, false, service.ErrGitOpsWebhookDeliveryConflict
	}
	if !strings.EqualFold(winPayloadSHA, payloadSHA256) || !winRevID.Valid {
		return model.GitOpsSQLRevision{}, false, service.ErrGitOpsWebhookDeliveryConflict
	}
	rev, err := scanGitOpsRevision(r.db.QueryRowContext(ctx, `select `+gitOpsRevisionSelectCols+gitOpsRevisionBaseFrom+` where r.id = ?`, winRevID.V), false)
	if err != nil {
		return model.GitOpsSQLRevision{}, false, err
	}
	return rev, true, nil
}

func (r *GitOpsSQLRepository) UpdateGitOpsRevisionWritebackState(ctx context.Context, revisionID uint64, state string) error {
	_, err := r.db.ExecContext(ctx, `
		update gitops_sql_revisions
		set status_writeback_state = ?, updated_at = utc_timestamp(6)
		where id = ?
	`, state, revisionID)
	return err
}

func (r *GitOpsSQLRepository) ListGitOpsSQLRevisions(ctx context.Context, status string, integrationID uint64, limit int) ([]model.GitOpsSQLRevision, error) {
	var conds []string
	var args []any
	if pred, predArgs, restricted := teamScopePredicate(ctx, "r.owning_team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}
	if status != "" {
		conds = append(conds, "r.status = ?")
		args = append(args, status)
	}
	if integrationID > 0 {
		conds = append(conds, "r.integration_id = ?")
		args = append(args, integrationID)
	}
	q := `select ` + gitOpsRevisionSelectCols + gitOpsRevisionBaseFrom
	if len(conds) > 0 {
		q += " where " + strings.Join(conds, " and ")
	}
	q += " order by r.created_at desc, r.id desc limit ?"
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list gitops revisions: %w", err)
	}
	defer rows.Close()
	out := make([]model.GitOpsSQLRevision, 0)
	for rows.Next() {
		rev, sErr := scanGitOpsRevision(rows, false)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, rev)
	}
	return out, rows.Err()
}

func (r *GitOpsSQLRepository) GetGitOpsSQLRevisionByID(ctx context.Context, id uint64) (*model.GitOpsSQLRevision, error) {
	q := `select ` + gitOpsRevisionSelectCols + gitOpsRevisionBaseFrom + ` where r.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "r.owning_team_id"); restricted {
		q += " and " + pred
		args = append(args, predArgs...)
	}
	rev, err := scanGitOpsRevision(r.db.QueryRowContext(ctx, q, args...), true)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrGitOpsRevisionNotFound
		}
		return nil, err
	}
	return &rev, nil
}

func (r *GitOpsSQLRepository) RejectGitOpsSQLRevisionWithAudit(ctx context.Context, actorUserID, id uint64) (model.GitOpsSQLRevision, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.GitOpsSQLRevision{}, err
	}
	defer func() { _ = tx.Rollback() }()

	q := `select ` + gitOpsRevisionSelectCols + gitOpsRevisionBaseFrom + ` where r.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "r.owning_team_id"); restricted {
		q += " and " + pred
		args = append(args, predArgs...)
	}
	q += " for update of r"
	cur, err := scanGitOpsRevision(tx.QueryRowContext(ctx, q, args...), true)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.GitOpsSQLRevision{}, service.ErrGitOpsRevisionNotFound
		}
		return model.GitOpsSQLRevision{}, err
	}
	if cur.Status != model.GitOpsSQLRevisionPendingAdoption {
		return model.GitOpsSQLRevision{}, service.ErrGitOpsRevisionInvalidTransition
	}
	if _, err := tx.ExecContext(ctx, `
		update gitops_sql_revisions
		set status = 'rejected', version = version + 1, updated_at = utc_timestamp(6)
		where id = ? and status = 'pending_adoption'
	`, id); err != nil {
		return model.GitOpsSQLRevision{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "gitops.sql_revision.rejected", []model.AuditChange{
		{Field: "gitops.revisionId", Operation: model.AuditChangeUpdate, After: id},
		{Field: "gitops.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: model.GitOpsSQLRevisionRejected},
	}); err != nil {
		return model.GitOpsSQLRevision{}, err
	}
	updated, err := scanGitOpsRevision(tx.QueryRowContext(ctx, `select `+gitOpsRevisionSelectCols+gitOpsRevisionBaseFrom+` where r.id = ?`, id), true)
	if err != nil {
		return model.GitOpsSQLRevision{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.GitOpsSQLRevision{}, err
	}
	return updated, nil
}

func (r *GitOpsSQLRepository) AdoptGitOpsSQLRevisionTx(ctx context.Context, in service.GitOpsSQLAdoptInput) (model.SQLRolloutRun, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}
	defer func() { _ = tx.Rollback() }()

	q := `select ` + gitOpsRevisionSelectCols + gitOpsRevisionBaseFrom + ` where r.id = ?`
	args := []any{in.RevisionID}
	if pred, predArgs, restricted := teamScopePredicate(ctx, "r.owning_team_id"); restricted {
		q += " and " + pred
		args = append(args, predArgs...)
	}
	q += " for update of r"
	rev, err := scanGitOpsRevision(tx.QueryRowContext(ctx, q, args...), true)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.SQLRolloutRun{}, service.ErrGitOpsRevisionNotFound
		}
		return model.SQLRolloutRun{}, err
	}
	if rev.Status != model.GitOpsSQLRevisionPendingAdoption {
		return model.SQLRolloutRun{}, service.ErrGitOpsRevisionInvalidTransition
	}

	revID := rev.ID
	run, err := createRolloutRunWithChildrenInTx(ctx, tx, in.Actor, rolloutCreateParams{
		PipelineID:       in.PipelineID,
		RequiredTeamID:   &rev.OwningTeamID,
		Title:            in.Title,
		Description:      in.Description,
		ChangeType:       in.ChangeType,
		RiskLevel:        in.RiskLevel,
		RollbackPlan:     in.RollbackPlan,
		SQLText:          rev.SQLText,
		SQLSHA256:        rev.SQLSHA256,
		SourceKind:       model.SQLRolloutSourceGitOpsPR,
		GitOpsRevisionID: &revID,
		GitRepo:          &rev.GitRepo,
		GitBranch:        &rev.GitBranch,
		GitCommitSHA:     &rev.GitCommitSHA,
		GitPRNumber:      rev.GitPRNumber,
		GitPRURL:         rev.GitPRURL,
		GitFilePath:      &rev.GitFilePath,
		Now:              in.Now,
	})
	if err != nil {
		return model.SQLRolloutRun{}, err
	}

	nowStr := formatMySQLUTC(in.Now)
	if _, err := tx.ExecContext(ctx, `
		update gitops_sql_revisions
		set status = 'adopted', adopted_by_user_id = ?, adopted_at = ?,
		    version = version + 1, updated_at = ?
		where id = ? and status = 'pending_adoption'
	`, in.Actor.ID, nowStr, nowStr, rev.ID); err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := insertOperationalAuditTx(ctx, tx, in.Actor.ID, nil, "gitops.sql_revision.adopted", []model.AuditChange{
		{Field: "gitops.revisionId", Operation: model.AuditChangeUpdate, After: rev.ID},
		{Field: "rollout.runId", Operation: model.AuditChangeAdd, After: run.ID},
		{Field: "rollout.runKey", Operation: model.AuditChangeAdd, After: run.RunKey},
	}); err != nil {
		return model.SQLRolloutRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SQLRolloutRun{}, err
	}
	return run, nil
}

func isMySQLForeignKeyError(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && (me.Number == 1451 || me.Number == 1452)
}

var _ service.GitOpsSQLRepository = (*GitOpsSQLRepository)(nil)
