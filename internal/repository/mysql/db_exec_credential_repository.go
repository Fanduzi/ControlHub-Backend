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

// DBExecCredentialRepository persists Vault-sealed db_execution_credentials
// (secret table #9) strictly isolated from query workbench and diagnostics.
type DBExecCredentialRepository struct {
	db *sql.DB
}

// NewDBExecCredentialRepository constructs a MySQL-backed DBExecCredentialRepository.
func NewDBExecCredentialRepository(db *sql.DB) *DBExecCredentialRepository {
	return &DBExecCredentialRepository{db: db}
}

const dbExecCredSelectCols = `
	c.id, c.name, c.resource_id, r.name, c.engine, c.bound_host, c.bound_port,
	c.allowed_databases_json, c.allowed_modes_json, c.max_dml_rows_per_change,
	c.secret_ref, c.dsn_ciphertext, c.key_id, c.enabled, c.version, c.policy_version,
	c.created_by_user_id, c.updated_by_user_id, c.rotated_at, c.created_at, c.updated_at
`

const dbExecCredFrom = `
	from db_execution_credentials c
	join resources r on r.id = c.resource_id
`

func (r *DBExecCredentialRepository) ListCredentials(ctx context.Context) ([]model.DBExecCredential, error) {
	rows, err := r.db.QueryContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` order by c.name asc, c.id asc`)
	if err != nil {
		return nil, fmt.Errorf("list db execution credentials: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBExecCredential, 0)
	for rows.Next() {
		rec, scanErr := scanDBExecCredRecord(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec.DBExecCredential)
	}
	return items, rows.Err()
}

// ListScopedEnabledCredentials returns strictly non-secret enabled execution
// credential summaries whose target resources are active (not archived) and
// visible under the caller's live AccessScope.
func (r *DBExecCredentialRepository) ListScopedEnabledCredentials(
	ctx context.Context,
	resourceID *uint64,
) ([]model.DBExecCredentialSummary, error) {
	query := `
		select c.id, c.name, c.resource_id, r.name, c.engine,
		       c.allowed_databases_json, c.allowed_modes_json,
		       c.max_dml_rows_per_change, c.enabled
		from db_execution_credentials c
		join resources r on r.id = c.resource_id
		where c.enabled = 1 and r.archived_at is null
	`
	args := make([]any, 0, 4)
	if resourceID != nil {
		query += " and c.resource_id = ?"
		args = append(args, *resourceID)
	}
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " order by c.name asc, c.id asc"

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped db execution credentials: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBExecCredentialSummary, 0)
	for rows.Next() {
		var (
			item     model.DBExecCredentialSummary
			dbsRaw   []byte
			modesRaw []byte
			enabled  int
		)
		if scanErr := rows.Scan(
			&item.ID, &item.Name, &item.ResourceID, &item.ResourceName, &item.Engine,
			&dbsRaw, &modesRaw, &item.MaxDMLRowsPerChange, &enabled,
		); scanErr != nil {
			return nil, scanErr
		}
		item.Enabled = enabled != 0
		item.AllowedDatabases = []string{}
		if len(dbsRaw) > 0 {
			_ = json.Unmarshal(dbsRaw, &item.AllowedDatabases)
		}
		item.AllowedModes = []string{}
		if len(modesRaw) > 0 {
			_ = json.Unmarshal(modesRaw, &item.AllowedModes)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *DBExecCredentialRepository) GetCredentialByID(ctx context.Context, id uint64) (*model.DBExecCredentialRecord, error) {
	rec, err := scanDBExecCredRecord(r.db.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDBExecCredentialNotFound
		}
		return nil, fmt.Errorf("get db execution credential: %w", err)
	}
	return &rec, nil
}

func (r *DBExecCredentialRepository) GetLiveResourceInfo(ctx context.Context, resourceID uint64) (*service.DBExecLiveResourceInfo, error) {
	return queryLiveDBExecResourceInfo(ctx, r.db, resourceID, false)
}

func queryLiveDBExecResourceInfo(ctx context.Context, q sqlQuerier, resourceID uint64, forShare bool) (*service.DBExecLiveResourceInfo, error) {
	query := `
		select r.id, r.name, r.resource_type, r.archived_at,
		       r.environment_id, e.name, e.tier, r.owner_id,
		       (select t.id from teams t where t.owner_id = r.owner_id and t.archived_at is null order by t.id asc limit 1),
		       p.engine, p.host, p.port
		from resources r
		join environments e on e.id = r.environment_id
		left join resource_profiles_database_instance p on p.resource_id = r.id
		where r.id = ?
	`
	if forShare {
		query += " for share of r"
	}
	var (
		info       service.DBExecLiveResourceInfo
		archivedAt sql.NullTime
		ownerID    sql.Null[uint64]
		teamID     sql.Null[uint64]
		profEngine sql.NullString
		profHost   sql.NullString
		profPort   sql.NullInt64
	)
	err := q.QueryRowContext(ctx, query, resourceID).Scan(
		&info.ResourceID, &info.ResourceName, &info.ResourceType, &archivedAt,
		&info.EnvironmentID, &info.EnvironmentName, &info.EnvironmentTier, &ownerID, &teamID,
		&profEngine, &profHost, &profPort,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get live database execution resource info: %w", err)
	}
	info.Archived = archivedAt.Valid
	info.OwnerID = nullUint64ToPtr(ownerID)
	info.OwningTeamID = nullUint64ToPtr(teamID)
	if profEngine.Valid {
		info.ProfileEngine = profEngine.String
	}
	if profHost.Valid {
		info.ProfileHost = profHost.String
	}
	if profPort.Valid {
		info.ProfilePort = int(profPort.Int64)
	}
	return &info, nil
}

func (r *DBExecCredentialRepository) CreateCredentialWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.DBExecCredentialRecord,
	now time.Time,
) (model.DBExecCredential, error) {
	dbsJSON, err := json.Marshal(rec.AllowedDatabases)
	if err != nil {
		return model.DBExecCredential{}, err
	}
	modesJSON, err := json.Marshal(rec.AllowedModes)
	if err != nil {
		return model.DBExecCredential{}, err
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBExecCredential{}, fmt.Errorf("begin create db exec credential tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := now.UTC().Truncate(time.Microsecond)
	res, err := tx.ExecContext(ctx, `
		insert into db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port,
			allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
			secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
			created_by_user_id, rotated_at, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?, ?, ?)
	`, rec.Name, rec.ResourceID, rec.Engine, rec.BoundHost, rec.BoundPort,
		string(dbsJSON), string(modesJSON), rec.MaxDMLRowsPerChange,
		rec.SecretRef, rec.DSNCiphertext, rec.KeyID, boolToTinyInt(rec.Enabled),
		actorUserID, nowUTC, nowUTC, nowUTC)
	if err != nil {
		if mapped := classifyDBExecCredError(err); mapped != nil {
			return model.DBExecCredential{}, mapped
		}
		return model.DBExecCredential{}, fmt.Errorf("insert db execution credential: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.DBExecCredential{}, err
	}
	credID := uint64(id64)

	// Audit strictly metadata — NEVER DSN, ciphertext, or secretRef.
	resID := rec.ResourceID
	changes := []model.AuditChange{
		{Field: "dbExecCredential.id", Operation: model.AuditChangeAdd, After: credID},
		{Field: "dbExecCredential.name", Operation: model.AuditChangeAdd, After: rec.Name},
		{Field: "dbExecCredential.resourceId", Operation: model.AuditChangeAdd, After: rec.ResourceID},
		{Field: "dbExecCredential.engine", Operation: model.AuditChangeAdd, After: rec.Engine},
		{Field: "dbExecCredential.maxDmlRowsPerChange", Operation: model.AuditChangeAdd, After: rec.MaxDMLRowsPerChange},
		{Field: "dbExecCredential.keyId", Operation: model.AuditChangeAdd, After: rec.KeyID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resID, "db_exec.credential.created", changes); err != nil {
		return model.DBExecCredential{}, err
	}

	created, err := scanDBExecCredRecord(tx.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ?`, credID))
	if err != nil {
		return model.DBExecCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBExecCredential{}, fmt.Errorf("commit create db exec credential tx: %w", err)
	}
	return created.DBExecCredential, nil
}

func (r *DBExecCredentialRepository) UpdateCredentialWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	in service.DBExecCredentialUpdateInput,
) (model.DBExecCredential, error) {
	dbsJSON, err := json.Marshal(in.AllowedDatabases)
	if err != nil {
		return model.DBExecCredential{}, err
	}
	modesJSON, err := json.Marshal(in.AllowedModes)
	if err != nil {
		return model.DBExecCredential{}, err
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBExecCredential{}, fmt.Errorf("begin update db exec credential tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBExecCredRecord(tx.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ? for update of c`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DBExecCredential{}, service.ErrDBExecCredentialNotFound
		}
		return model.DBExecCredential{}, err
	}
	if cur.Version != in.LoadedVersion || (in.ExpectedVersion != nil && cur.Version != *in.ExpectedVersion) {
		return model.DBExecCredential{}, service.ErrDBExecCredentialConflict
	}

	nowUTC := in.Now.UTC().Truncate(time.Microsecond)
	rotated := in.NewCiphertext != nil && in.NewKeyID != nil
	nextCT := cur.DSNCiphertext
	nextKeyID := cur.KeyID
	nextRotatedAt := cur.RotatedAt.UTC().Truncate(time.Microsecond)
	if rotated {
		nextCT = *in.NewCiphertext
		nextKeyID = *in.NewKeyID
		nextRotatedAt = nowUTC
	}
	nextVersion := cur.Version + 1
	nextPolicyVersion := cur.PolicyVersion
	if in.PolicyChanged || rotated {
		nextPolicyVersion = cur.PolicyVersion + 1
	}

	if _, err := tx.ExecContext(ctx, `
		update db_execution_credentials
		set name = ?, bound_host = ?, bound_port = ?,
		    allowed_databases_json = ?, allowed_modes_json = ?,
		    max_dml_rows_per_change = ?,
		    dsn_ciphertext = ?, key_id = ?, enabled = ?,
		    version = ?, policy_version = ?,
		    updated_by_user_id = ?, rotated_at = ?, updated_at = ?
		where id = ?
	`, in.Name, in.BoundHost, in.BoundPort,
		string(dbsJSON), string(modesJSON),
		in.MaxDMLRowsPerChange,
		nextCT, nextKeyID, boolToTinyInt(in.Enabled),
		nextVersion, nextPolicyVersion,
		actorUserID, nextRotatedAt, nowUTC, cur.ID); err != nil {
		if mapped := classifyDBExecCredError(err); mapped != nil {
			return model.DBExecCredential{}, mapped
		}
		return model.DBExecCredential{}, fmt.Errorf("update db execution credential: %w", err)
	}

	eventType := "db_exec.credential.updated"
	if rotated {
		eventType = "db_exec.credential.rotated"
	}
	resID := cur.ResourceID
	changes := []model.AuditChange{
		{Field: "dbExecCredential.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "dbExecCredential.name", Operation: model.AuditChangeUpdate, Before: cur.Name, After: in.Name},
		{Field: "dbExecCredential.enabled", Operation: model.AuditChangeUpdate, Before: cur.Enabled, After: in.Enabled},
		{Field: "dbExecCredential.version", Operation: model.AuditChangeUpdate, Before: cur.Version, After: nextVersion},
		{Field: "dbExecCredential.policyVersion", Operation: model.AuditChangeUpdate, Before: cur.PolicyVersion, After: nextPolicyVersion},
		{Field: "dbExecCredential.rotated", Operation: model.AuditChangeUpdate, After: rotated},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resID, eventType, changes); err != nil {
		return model.DBExecCredential{}, err
	}

	updated, err := scanDBExecCredRecord(tx.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ?`, cur.ID))
	if err != nil {
		return model.DBExecCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBExecCredential{}, fmt.Errorf("commit update db exec credential tx: %w", err)
	}
	return updated.DBExecCredential, nil
}

func (r *DBExecCredentialRepository) DeleteCredentialWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete db exec credential tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanDBExecCredRecord(tx.QueryRowContext(ctx, `select `+dbExecCredSelectCols+dbExecCredFrom+` where c.id = ? for update of c`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrDBExecCredentialNotFound
		}
		return err
	}

	var inUse bool
	if err := tx.QueryRowContext(ctx, `
		select exists(select 1 from change_sql_execution_plans where exec_credential_id = ? limit 1)
		    or exists(select 1 from change_sql_executions where exec_credential_id = ? limit 1)
	`, cur.ID, cur.ID).Scan(&inUse); err != nil {
		return fmt.Errorf("check db execution credential references: %w", err)
	}
	if inUse {
		return service.ErrDBExecCredentialInUse
	}
	if _, err := tx.ExecContext(ctx, `delete from db_execution_credentials where id = ?`, cur.ID); err != nil {
		if mapped := classifyDBExecCredError(err); mapped != nil {
			return mapped
		}
		return fmt.Errorf("delete db execution credential: %w", err)
	}
	resID := cur.ResourceID
	changes := []model.AuditChange{
		{Field: "dbExecCredential.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "dbExecCredential.name", Operation: model.AuditChangeRemove, Before: cur.Name},
		{Field: "dbExecCredential.engine", Operation: model.AuditChangeRemove, Before: cur.Engine},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resID, "db_exec.credential.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *DBExecCredentialRepository) RecordCredentialTestAudit(
	ctx context.Context,
	actorUserID, credID, resourceID uint64,
	flavor, version string,
	reachable bool,
) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	resID := resourceID
	changes := []model.AuditChange{
		{Field: "dbExecCredential.id", Operation: model.AuditChangeUpdate, After: credID},
		{Field: "dbExecCredential.reachable", Operation: model.AuditChangeUpdate, After: reachable},
		{Field: "dbExecCredential.serverFlavor", Operation: model.AuditChangeUpdate, After: flavor},
		{Field: "dbExecCredential.engineVersion", Operation: model.AuditChangeUpdate, After: version},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resID, "db_exec.credential.tested", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// RewrapCredentialSecretsWithAudit performs lock-free optimistic CAS Vault
// rewrap across db_execution_credentials (table #9) using byte-exact collation
// matching (COLLATE utf8mb4_0900_bin) while strictly preserving policy_version
// so key rotation NEVER invalidates already-approved SQL execution plans.
func (r *DBExecCredentialRepository) RewrapCredentialSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(row service.DBExecCredentialRewrapRow) (newCT, newKeyID string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, secret_ref, dsn_ciphertext, key_id
		from db_execution_credentials
		order by id asc
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("list db execution credentials for rewrap: %w", err)
	}
	var items []service.DBExecCredentialRewrapRow
	for rows.Next() {
		var row service.DBExecCredentialRewrapRow
		if scanErr := rows.Scan(&row.ID, &row.SecretRef, &row.DSNCiphertext, &row.KeyID); scanErr != nil {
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
				update db_execution_credentials
				set dsn_ciphertext = ?, key_id = ?, updated_by_user_id = ?, updated_at = utc_timestamp(6)
				where id = ? and dsn_ciphertext collate utf8mb4_0900_bin = ?
			`, newCT, newKeyID, actorUserID, it.ID, it.DSNCiphertext)
		} else {
			execRes, err = r.db.ExecContext(ctx, `
				update db_execution_credentials
				set dsn_ciphertext = ?, key_id = ?, updated_at = utc_timestamp(6)
				where id = ? and dsn_ciphertext collate utf8mb4_0900_bin = ?
			`, newCT, newKeyID, it.ID, it.DSNCiphertext)
		}
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped db execution credential %d: %w", it.ID, err)
		}
		affected, err := execRes.RowsAffected()
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("read rewrapped db execution credential %d rows affected: %w", it.ID, err)
		}
		if affected == 0 {
			res.SkippedCount++
			continue
		}
		res.RewrappedCount++
	}

	if actorUserID > 0 || res.RewrappedCount > 0 {
		changes := []model.AuditChange{
			{Field: "dbExecCredential.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "dbExecCredential.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "dbExecCredential.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "dbExecCredential.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertStandaloneVaultAudit(ctx, r.db, actorUserID, "db_exec.credential.vault_rewrapped", changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	return res, nil
}

func scanDBExecCredRecord(s alertRowScanner) (model.DBExecCredentialRecord, error) {
	var (
		rec       model.DBExecCredentialRecord
		dbsRaw    []byte
		modesRaw  []byte
		enabled   int
		updatedBy sql.Null[uint64]
	)
	if err := s.Scan(
		&rec.ID, &rec.Name, &rec.ResourceID, &rec.ResourceName, &rec.Engine, &rec.BoundHost, &rec.BoundPort,
		&dbsRaw, &modesRaw, &rec.MaxDMLRowsPerChange,
		&rec.SecretRef, &rec.DSNCiphertext, &rec.KeyID, &enabled, &rec.Version, &rec.PolicyVersion,
		&rec.CreatedByUserID, &updatedBy, &rec.RotatedAt, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.DBExecCredentialRecord{}, err
	}
	rec.Enabled = enabled != 0
	rec.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	rec.RotatedAt = rec.RotatedAt.UTC()
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	rec.AllowedDatabases = []string{}
	if len(dbsRaw) > 0 {
		_ = json.Unmarshal(dbsRaw, &rec.AllowedDatabases)
	}
	rec.AllowedModes = []string{}
	if len(modesRaw) > 0 {
		_ = json.Unmarshal(modesRaw, &rec.AllowedModes)
	}
	return rec, nil
}

func classifyDBExecCredError(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return nil
	}
	switch me.Number {
	case 1062:
		if strings.Contains(me.Message, "uk_db_exec_creds_name") || strings.Contains(me.Message, "uk_db_exec_creds_secret_ref") {
			return service.ErrDBExecCredentialConflict
		}
		return service.ErrConflict
	case 1451:
		return service.ErrDBExecCredentialInUse
	default:
		return nil
	}
}

var _ service.DBExecCredentialRepository = (*DBExecCredentialRepository)(nil)
