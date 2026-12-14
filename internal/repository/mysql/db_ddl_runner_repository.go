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

// DBDDLRunnerRepository persists pull-based external DDL runner registrations
// in db_ddl_runners and executes lease-fenced runner protocol transitions.
type DBDDLRunnerRepository struct {
	db               *sql.DB
	onRolloutOutcome func(outcome string)
}

// NewDBDDLRunnerRepository constructs a MySQL-backed DBDDLRunnerRepository.
func NewDBDDLRunnerRepository(db *sql.DB) *DBDDLRunnerRepository {
	return &DBDDLRunnerRepository{db: db}
}

// WithRolloutOutcomeObserver registers a post-commit callback invoked whenever
// a pull-mode DDL runner job fail-stops or completes a parent SQL rollout run.
func (r *DBDDLRunnerRepository) WithRolloutOutcomeObserver(fn func(outcome string)) *DBDDLRunnerRepository {
	if r != nil {
		r.onRolloutOutcome = fn
	}
	return r
}

func (r *DBDDLRunnerRepository) notifyRolloutOutcome(outcome string) {
	if r != nil && r.onRolloutOutcome != nil && outcome != "" {
		r.onRolloutOutcome(outcome)
	}
}

const dbDDLRunnerSelectCols = `
	r.id, r.name, r.runner_key, r.token_hash, r.previous_token_hash,
	r.previous_token_expires_at, r.scope_environment_id,
	r.allowed_resource_ids_json, r.allowed_modes_json, r.pinned_image_digest,
	r.tool_versions_json, r.last_heartbeat_at, r.status, r.version,
	r.created_by_user_id, r.updated_by_user_id, r.created_at, r.updated_at
`

func (r *DBDDLRunnerRepository) ListRunners(ctx context.Context) ([]model.DBDDLRunner, error) {
	rows, err := r.db.QueryContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r order by r.name asc, r.id asc`)
	if err != nil {
		return nil, fmt.Errorf("list db ddl runners: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBDDLRunner, 0)
	for rows.Next() {
		rec, scanErr := scanDBDDLRunnerRecord(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec.DBDDLRunner)
	}
	return items, rows.Err()
}

func (r *DBDDLRunnerRepository) GetRunnerByID(ctx context.Context, id uint64) (*model.DBDDLRunnerRecord, error) {
	rec, err := scanDBDDLRunnerRecord(r.db.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDBDDLRunnerNotFound
		}
		return nil, fmt.Errorf("get db ddl runner: %w", err)
	}
	return &rec, nil
}

func (r *DBDDLRunnerRepository) VerifyRunnerScopeAndResources(ctx context.Context, scopeEnvID *uint64, resourceIDs []uint64) error {
	if scopeEnvID != nil {
		var envCount int
		if err := r.db.QueryRowContext(ctx, `select count(*) from environments where id = ?`, *scopeEnvID).Scan(&envCount); err != nil {
			return fmt.Errorf("verify runner scope environment: %w", err)
		}
		if envCount == 0 {
			return fmt.Errorf("%w: scopeEnvironmentId %d does not exist", service.ErrValidationFailed, *scopeEnvID)
		}
	}
	for _, resID := range resourceIDs {
		var (
			resType    string
			archivedAt sql.NullTime
			envID      uint64
		)
		err := r.db.QueryRowContext(ctx, `select resource_type, archived_at, environment_id from resources where id = ?`, resID).Scan(&resType, &archivedAt, &envID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: allowedResourceIds entry %d not found", service.ErrValidationFailed, resID)
			}
			return fmt.Errorf("verify runner resource %d: %w", resID, err)
		}
		if archivedAt.Valid || resType != "database_instance" {
			return fmt.Errorf("%w: allowedResourceIds entry %d must be an active database_instance resource", service.ErrValidationFailed, resID)
		}
		if scopeEnvID != nil && envID != *scopeEnvID {
			return fmt.Errorf("%w: allowedResourceIds entry %d belongs to environment %d outside scopeEnvironmentId %d", service.ErrValidationFailed, resID, envID, *scopeEnvID)
		}
	}
	return nil
}

func (r *DBDDLRunnerRepository) CreateRunnerWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.DBDDLRunnerRecord,
	now time.Time,
) (model.DBDDLRunner, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBDDLRunner{}, fmt.Errorf("begin create db ddl runner tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	resJSON, err := json.Marshal(rec.AllowedResourceIDs)
	if err != nil {
		return model.DBDDLRunner{}, err
	}
	modesJSON, err := json.Marshal(rec.AllowedModes)
	if err != nil {
		return model.DBDDLRunner{}, err
	}

	tmpKey := newTempEntityKey("TMPDDLRUN")
	nowStr := formatMySQLUTC(now)
	res, err := tx.ExecContext(ctx, `
		insert into db_ddl_runners (
			name, runner_key, token_hash, scope_environment_id,
			allowed_resource_ids_json, allowed_modes_json, pinned_image_digest,
			status, version, created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, 'active', 1, ?, ?, ?)
	`, rec.Name, tmpKey, rec.TokenHash, nullableUint64Ptr(rec.ScopeEnvironmentID),
		string(resJSON), string(modesJSON), rec.PinnedImageDigest,
		actorUserID, nowStr, nowStr)
	if err != nil {
		if mapped := classifyDBDDLRunnerError(err); mapped != nil {
			return model.DBDDLRunner{}, mapped
		}
		return model.DBDDLRunner{}, fmt.Errorf("insert db ddl runner: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.DBDDLRunner{}, err
	}
	id := uint64(id64)
	runnerKey := fmt.Sprintf("DDLRUN-%06d", id)
	if _, err := tx.ExecContext(ctx, `update db_ddl_runners set runner_key = ? where id = ?`, runnerKey, id); err != nil {
		return model.DBDDLRunner{}, fmt.Errorf("assign db ddl runner key: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runner.id", Operation: model.AuditChangeAdd, After: id},
		{Field: "runner.key", Operation: model.AuditChangeAdd, After: runnerKey},
		{Field: "runner.name", Operation: model.AuditChangeAdd, After: rec.Name},
		{Field: "runner.allowedResourceIds", Operation: model.AuditChangeAdd, After: rec.AllowedResourceIDs},
		{Field: "runner.allowedModes", Operation: model.AuditChangeAdd, After: rec.AllowedModes},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "db_ddl_runner.created", changes); err != nil {
		return model.DBDDLRunner{}, err
	}

	created, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ?`, id))
	if err != nil {
		return model.DBDDLRunner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBDDLRunner{}, fmt.Errorf("commit create db ddl runner tx: %w", err)
	}
	return created.DBDDLRunner, nil
}

func (r *DBDDLRunnerRepository) UpdateRunnerWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	in service.DBDDLRunnerUpdateInput,
) (model.DBDDLRunner, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBDDLRunner{}, fmt.Errorf("begin update db ddl runner tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DBDDLRunner{}, service.ErrDBDDLRunnerNotFound
		}
		return model.DBDDLRunner{}, err
	}
	wantVersion := in.LoadedVersion
	if in.ExpectedVersion != nil {
		wantVersion = *in.ExpectedVersion
	}
	if cur.Version != wantVersion {
		return model.DBDDLRunner{}, service.ErrDBDDLRunnerConflict
	}

	resJSON, err := json.Marshal(in.AllowedResourceIDs)
	if err != nil {
		return model.DBDDLRunner{}, err
	}
	modesJSON, err := json.Marshal(in.AllowedModes)
	if err != nil {
		return model.DBDDLRunner{}, err
	}
	nowStr := formatMySQLUTC(in.Now)
	if _, err := tx.ExecContext(ctx, `
		update db_ddl_runners
		set status = ?,
		    allowed_resource_ids_json = ?,
		    allowed_modes_json = ?,
		    pinned_image_digest = ?,
		    version = version + 1,
		    updated_by_user_id = ?,
		    updated_at = ?
		where id = ? and version = ?
	`, in.Status, string(resJSON), string(modesJSON), in.PinnedImageDigest, actorUserID, nowStr, id, wantVersion); err != nil {
		if mapped := classifyDBDDLRunnerError(err); mapped != nil {
			return model.DBDDLRunner{}, mapped
		}
		return model.DBDDLRunner{}, fmt.Errorf("update db ddl runner: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runner.id", Operation: model.AuditChangeUpdate, After: id},
		{Field: "runner.status", Operation: model.AuditChangeUpdate, Before: cur.Status, After: in.Status},
		{Field: "runner.allowedResourceIds", Operation: model.AuditChangeUpdate, Before: cur.AllowedResourceIDs, After: in.AllowedResourceIDs},
		{Field: "runner.allowedModes", Operation: model.AuditChangeUpdate, Before: cur.AllowedModes, After: in.AllowedModes},
		{Field: "runner.pinnedImageDigest", Operation: model.AuditChangeUpdate, Before: cur.PinnedImageDigest, After: in.PinnedImageDigest},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "db_ddl_runner.updated", changes); err != nil {
		return model.DBDDLRunner{}, err
	}

	updated, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ?`, id))
	if err != nil {
		return model.DBDDLRunner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBDDLRunner{}, fmt.Errorf("commit update db ddl runner tx: %w", err)
	}
	return updated.DBDDLRunner, nil
}

func (r *DBDDLRunnerRepository) RotateRunnerTokenWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	newTokenHash string,
	graceMinutes int,
	now time.Time,
) (model.DBDDLRunner, *time.Time, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBDDLRunner{}, nil, fmt.Errorf("begin rotate db ddl runner token tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DBDDLRunner{}, nil, service.ErrDBDDLRunnerNotFound
		}
		return model.DBDDLRunner{}, nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		update db_ddl_runners
		set previous_token_hash = token_hash,
		    previous_token_expires_at = date_add(utc_timestamp(6), interval ? minute),
		    token_hash = ?,
		    version = version + 1,
		    updated_by_user_id = ?,
		    updated_at = utc_timestamp(6)
		where id = ?
	`, graceMinutes, newTokenHash, actorUserID, id); err != nil {
		if mapped := classifyDBDDLRunnerError(err); mapped != nil {
			return model.DBDDLRunner{}, nil, mapped
		}
		return model.DBDDLRunner{}, nil, fmt.Errorf("rotate db ddl runner token: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runner.id", Operation: model.AuditChangeUpdate, After: id},
		{Field: "runner.key", Operation: model.AuditChangeUpdate, After: cur.RunnerKey},
		{Field: "runner.tokenGraceMinutes", Operation: model.AuditChangeUpdate, After: graceMinutes},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "db_ddl_runner.token_rotated", changes); err != nil {
		return model.DBDDLRunner{}, nil, err
	}

	updated, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ?`, id))
	if err != nil {
		return model.DBDDLRunner{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBDDLRunner{}, nil, fmt.Errorf("commit rotate db ddl runner token tx: %w", err)
	}
	return updated.DBDDLRunner, updated.PreviousTokenExpiresAt, nil
}

func (r *DBDDLRunnerRepository) DeleteRunnerWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete db ddl runner tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBDDLRunnerRecord(tx.QueryRowContext(ctx, `select `+dbDDLRunnerSelectCols+` from db_ddl_runners r where r.id = ? for update`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrDBDDLRunnerNotFound
		}
		return err
	}

	if _, err := tx.ExecContext(ctx, `delete from db_ddl_runners where id = ?`, id); err != nil {
		if mapped := classifyDBDDLRunnerError(err); mapped != nil {
			return mapped
		}
		return fmt.Errorf("delete db ddl runner: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "runner.id", Operation: model.AuditChangeRemove, Before: id},
		{Field: "runner.key", Operation: model.AuditChangeRemove, Before: cur.RunnerKey},
		{Field: "runner.name", Operation: model.AuditChangeRemove, Before: cur.Name},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "db_ddl_runner.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *DBDDLRunnerRepository) AuthenticateRunnerTokenHash(ctx context.Context, tokenHash string) (*model.DBDDLRunnerRecord, error) {
	rec, err := scanDBDDLRunnerRecord(r.db.QueryRowContext(ctx, `
		select `+dbDDLRunnerSelectCols+`
		from db_ddl_runners r
		where r.status <> 'revoked'
		  and (
		      r.token_hash = ?
		      or (
		          r.previous_token_hash = ?
		          and r.previous_token_expires_at is not null
		          and r.previous_token_expires_at > utc_timestamp(6)
		      )
		  )
		limit 1
	`, tokenHash, tokenHash))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDDLRunnerUnauthorized
		}
		return nil, fmt.Errorf("authenticate db ddl runner: %w", err)
	}
	return &rec, nil
}

func (r *DBDDLRunnerRepository) RecordRunnerHeartbeat(
	ctx context.Context,
	runnerID uint64,
	toolVersionsJSON json.RawMessage,
) (model.DDLRunnerHeartbeatResponse, error) {
	var tvArg any
	if len(toolVersionsJSON) > 0 {
		tvArg = string(toolVersionsJSON)
	}
	res, err := r.db.ExecContext(ctx, `
		update db_ddl_runners
		set last_heartbeat_at = utc_timestamp(6),
		    tool_versions_json = coalesce(?, tool_versions_json),
		    updated_at = utc_timestamp(6)
		where id = ? and status <> 'revoked'
	`, tvArg, runnerID)
	if err != nil {
		return model.DDLRunnerHeartbeatResponse{}, fmt.Errorf("record runner heartbeat: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return model.DDLRunnerHeartbeatResponse{}, err
	}
	if n == 0 {
		return model.DDLRunnerHeartbeatResponse{}, service.ErrDDLRunnerUnauthorized
	}

	var out model.DDLRunnerHeartbeatResponse
	var hbAt time.Time
	if err := r.db.QueryRowContext(ctx, `
		select id, runner_key, status, last_heartbeat_at
		from db_ddl_runners where id = ?
	`, runnerID).Scan(&out.RunnerID, &out.RunnerKey, &out.Status, &hbAt); err != nil {
		return model.DDLRunnerHeartbeatResponse{}, err
	}
	out.LastHeartbeatAt = hbAt.UTC()
	return out, nil
}

func scanDBDDLRunnerRecord(s alertRowScanner) (model.DBDDLRunnerRecord, error) {
	var (
		rec         model.DBDDLRunnerRecord
		prevHash    sql.NullString
		prevExp     sql.NullTime
		scopeEnvID  sql.Null[uint64]
		resRaw      []byte
		modesRaw    []byte
		tvRaw       []byte
		lastHB      sql.NullTime
		updatedByID sql.Null[uint64]
	)
	if err := s.Scan(
		&rec.ID, &rec.Name, &rec.RunnerKey, &rec.TokenHash, &prevHash,
		&prevExp, &scopeEnvID,
		&resRaw, &modesRaw, &rec.PinnedImageDigest,
		&tvRaw, &lastHB, &rec.Status, &rec.Version,
		&rec.CreatedByUserID, &updatedByID, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.DBDDLRunnerRecord{}, err
	}
	rec.PreviousTokenHash = nullStringToPtr(prevHash)
	rec.PreviousTokenExpiresAt = nullTimeToPtr(prevExp)
	rec.ScopeEnvironmentID = nullUint64ToPtr(scopeEnvID)
	rec.LastHeartbeatAt = nullTimeToPtr(lastHB)
	rec.UpdatedByUserID = nullUint64ToPtr(updatedByID)
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()

	if len(resRaw) > 0 && string(resRaw) != "null" {
		_ = json.Unmarshal(resRaw, &rec.AllowedResourceIDs)
	}
	if rec.AllowedResourceIDs == nil {
		rec.AllowedResourceIDs = []uint64{}
	}
	if len(modesRaw) > 0 && string(modesRaw) != "null" {
		_ = json.Unmarshal(modesRaw, &rec.AllowedModes)
	}
	if rec.AllowedModes == nil {
		rec.AllowedModes = []string{}
	}
	if len(tvRaw) > 0 && string(tvRaw) != "null" {
		var tv model.DBDDLRunnerToolVersions
		if json.Unmarshal(tvRaw, &tv) == nil {
			rec.ToolVersions = &tv
		}
	}
	return rec, nil
}

func classifyDBDDLRunnerError(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return nil
	}
	switch me.Number {
	case 1062:
		return service.ErrDBDDLRunnerConflict
	case 1451:
		return service.ErrDBDDLRunnerInUse
	default:
		if strings.Contains(strings.ToLower(me.Message), "foreign key") {
			return service.ErrDBDDLRunnerInUse
		}
		return nil
	}
}

var _ service.DBDDLRunnerRepository = (*DBDDLRunnerRepository)(nil)
