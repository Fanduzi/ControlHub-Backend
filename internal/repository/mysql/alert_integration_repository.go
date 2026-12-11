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
	"github.com/fan/controlhub/internal/readmodel"
	"github.com/fan/controlhub/internal/service"
)

// AlertIntegrationRepository persists alert_integrations, alert_silences, and
// batched alert intake with atomic audits and live denormalized AccessScope filtering.
type AlertIntegrationRepository struct {
	db        *sql.DB
	readModel *readmodel.Store
}

// NewAlertIntegrationRepository constructs a MySQL-backed AlertIntegrationRepository.
func NewAlertIntegrationRepository(db *sql.DB) *AlertIntegrationRepository {
	return &AlertIntegrationRepository{db: db}
}

// WithReadModel attaches the control-plane RCU store so incident correlation
// records the observed correlation_snapshot_version ([W1-P1-4]).
func (r *AlertIntegrationRepository) WithReadModel(store *readmodel.Store) *AlertIntegrationRepository {
	r.readModel = store
	return r
}

func denormalizedScopePredicate(ctx context.Context, envCol, ownerCol, teamCol string) (string, []any, bool) {
	scope, ok := model.AccessScopeFromContext(ctx)
	if !ok || scope.Unrestricted {
		return "", nil, false
	}
	return scope.DenormalizedScopeSQLPredicate(envCol, ownerCol, teamCol)
}

const alertIntegrationSelectCols = `
	id, integration_key, name, provider, hmac_enabled, external_system,
	allowed_environment_id, allowed_owner_id, default_environment_id, default_team_id,
	max_priority, is_active, created_by_user_id, updated_by_user_id,
	last_ingested_at, created_at, updated_at
`

func (r *AlertIntegrationRepository) ListAlertIntegrations(ctx context.Context) ([]model.AlertIntegration, error) {
	rows, err := r.db.QueryContext(ctx, `select `+alertIntegrationSelectCols+` from alert_integrations order by id desc`)
	if err != nil {
		return nil, fmt.Errorf("list alert integrations: %w", err)
	}
	defer rows.Close()

	items := make([]model.AlertIntegration, 0)
	for rows.Next() {
		item, err := scanAlertIntegration(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *AlertIntegrationRepository) GetAlertIntegrationByID(ctx context.Context, id uint64) (*model.AlertIntegration, error) {
	item, err := scanAlertIntegration(r.db.QueryRowContext(ctx, `select `+alertIntegrationSelectCols+` from alert_integrations where id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrAlertIntegrationNotFound
		}
		return nil, err
	}
	return &item, nil
}

func (r *AlertIntegrationRepository) GetAlertIntegrationByKey(ctx context.Context, integrationKey string) (*model.AlertIntegrationRecord, error) {
	row := r.db.QueryRowContext(ctx, `
		select id, integration_key, name, provider, secret_sha256, hmac_enabled, coalesce(secret_ciphertext, ''),
		       external_system, allowed_environment_id, allowed_owner_id, default_environment_id, default_team_id,
		       max_priority, is_active, created_by_user_id, updated_by_user_id, last_ingested_at, created_at, updated_at
		from alert_integrations
		where integration_key = ?
	`, integrationKey)
	rec, err := scanAlertIntegrationRecord(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrAlertIntegrationNotFound
		}
		return nil, err
	}
	return &rec, nil
}

func (r *AlertIntegrationRepository) CreateAlertIntegrationWithAudit(
	ctx context.Context,
	actorUserID uint64,
	integrationKey string,
	req model.AlertIntegrationCreateRequest,
	secretSHA256 [32]byte,
	secretCiphertext string,
) (model.AlertIntegration, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AlertIntegration{}, fmt.Errorf("begin create alert integration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := validateIntegrationRefsTx(ctx, tx, req.AllowedEnvironmentID, req.AllowedOwnerID, req.DefaultEnvironmentID, req.DefaultTeamID); err != nil {
		return model.AlertIntegration{}, err
	}

	isActive := true
	if req.IsActive != nil {
		isActive = *req.IsActive
	}
	hmacEnabled := false
	if req.HMACEnabled != nil {
		hmacEnabled = *req.HMACEnabled
	}
	maxPrio := model.AlertMaxPriorityP1
	if req.MaxPriority != nil && *req.MaxPriority != "" {
		maxPrio = *req.MaxPriority
	}

	var extSysArg, cipherArg any
	if req.ExternalSystem != nil && *req.ExternalSystem != "" {
		extSysArg = *req.ExternalSystem
	}
	if secretCiphertext != "" {
		cipherArg = secretCiphertext
	}

	res, err := tx.ExecContext(ctx, `
		insert into alert_integrations (
			integration_key, name, provider, secret_sha256, hmac_enabled, secret_ciphertext,
			external_system, allowed_environment_id, allowed_owner_id, default_environment_id,
			default_team_id, max_priority, is_active, created_by_user_id
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, integrationKey, req.Name, req.Provider, secretSHA256[:], hmacEnabled, cipherArg,
		extSysArg, nullableUint64Ptr(req.AllowedEnvironmentID), nullableUint64Ptr(req.AllowedOwnerID),
		nullableUint64Ptr(req.DefaultEnvironmentID), nullableUint64Ptr(req.DefaultTeamID),
		maxPrio, isActive, actorUserID)
	if err != nil {
		if classified := classifyAlertIntegrationErr(err); classified != nil {
			return model.AlertIntegration{}, classified
		}
		return model.AlertIntegration{}, fmt.Errorf("insert alert integration: %w", err)
	}
	insertedID, err := res.LastInsertId()
	if err != nil {
		return model.AlertIntegration{}, err
	}
	id := uint64(insertedID)

	changes := []model.AuditChange{
		{Field: "alertIntegration.id", Operation: model.AuditChangeAdd, After: id},
		{Field: "alertIntegration.provider", Operation: model.AuditChangeAdd, After: req.Provider},
		{Field: "alertIntegration.maxPriority", Operation: model.AuditChangeAdd, After: maxPrio},
		{Field: "alertIntegration.hmacEnabled", Operation: model.AuditChangeAdd, After: hmacEnabled},
		{Field: "alertIntegration.isActive", Operation: model.AuditChangeAdd, After: isActive},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "alert_integration.created", changes); err != nil {
		return model.AlertIntegration{}, err
	}

	created, err := loadAlertIntegrationTx(ctx, tx, id)
	if err != nil {
		return model.AlertIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.AlertIntegration{}, fmt.Errorf("commit create alert integration tx: %w", err)
	}
	return created, nil
}

func (r *AlertIntegrationRepository) UpdateAlertIntegrationWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	req model.AlertIntegrationUpdateRequest,
) (model.AlertIntegration, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AlertIntegration{}, fmt.Errorf("begin update alert integration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		curName, curMaxPrio                        string
		curHMAC, curActive                         bool
		curExtSys                                  sql.NullString
		curAllowEnv, curAllowOwner, curEnv, curTea sql.Null[uint64]
	)
	if err := tx.QueryRowContext(ctx, `
		select name, hmac_enabled, external_system, allowed_environment_id, allowed_owner_id,
		       default_environment_id, default_team_id, max_priority, is_active
		from alert_integrations
		where id = ?
		for update
	`, id).Scan(&curName, &curHMAC, &curExtSys, &curAllowEnv, &curAllowOwner, &curEnv, &curTea, &curMaxPrio, &curActive); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.AlertIntegration{}, service.ErrAlertIntegrationNotFound
		}
		return model.AlertIntegration{}, err
	}

	nextName := curName
	nextHMAC := curHMAC
	nextMaxPrio := curMaxPrio
	nextActive := curActive
	nextExtSys := nullStringToPtr(curExtSys)
	nextAllowEnv := nullUint64ToPtr(curAllowEnv)
	nextAllowOwner := nullUint64ToPtr(curAllowOwner)
	nextDefEnv := nullUint64ToPtr(curEnv)
	nextDefTeam := nullUint64ToPtr(curTea)

	if req.Name != nil {
		nextName = *req.Name
	}
	if req.HMACEnabled != nil {
		nextHMAC = *req.HMACEnabled
	}
	if req.ExternalSystemSet {
		nextExtSys = req.ExternalSystem
	}
	if req.AllowedEnvironmentIDSet {
		nextAllowEnv = req.AllowedEnvironmentID
	}
	if req.AllowedOwnerIDSet {
		nextAllowOwner = req.AllowedOwnerID
	}
	if req.DefaultEnvironmentIDSet {
		nextDefEnv = req.DefaultEnvironmentID
	}
	if req.DefaultTeamIDSet {
		nextDefTeam = req.DefaultTeamID
	}
	if req.MaxPriority != nil {
		nextMaxPrio = *req.MaxPriority
	}
	if req.IsActive != nil {
		nextActive = *req.IsActive
	}

	if err := validateIntegrationRefsTx(ctx, tx, nextAllowEnv, nextAllowOwner, nextDefEnv, nextDefTeam); err != nil {
		return model.AlertIntegration{}, err
	}

	var extSysArg any
	if nextExtSys != nil && *nextExtSys != "" {
		extSysArg = *nextExtSys
	}
	if _, err := tx.ExecContext(ctx, `
		update alert_integrations
		set name = ?, hmac_enabled = ?, external_system = ?,
		    allowed_environment_id = ?, allowed_owner_id = ?,
		    default_environment_id = ?, default_team_id = ?,
		    max_priority = ?, is_active = ?, updated_by_user_id = ?
		where id = ?
	`, nextName, nextHMAC, extSysArg,
		nullableUint64Ptr(nextAllowEnv), nullableUint64Ptr(nextAllowOwner),
		nullableUint64Ptr(nextDefEnv), nullableUint64Ptr(nextDefTeam),
		nextMaxPrio, nextActive, actorUserID, id); err != nil {
		return model.AlertIntegration{}, fmt.Errorf("update alert integration: %w", err)
	}

	changes := []model.AuditChange{
		{Field: "alertIntegration.id", Operation: model.AuditChangeUpdate, After: id},
		{Field: "alertIntegration.maxPriority", Operation: model.AuditChangeUpdate, Before: curMaxPrio, After: nextMaxPrio},
		{Field: "alertIntegration.hmacEnabled", Operation: model.AuditChangeUpdate, Before: curHMAC, After: nextHMAC},
		{Field: "alertIntegration.isActive", Operation: model.AuditChangeUpdate, Before: curActive, After: nextActive},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "alert_integration.updated", changes); err != nil {
		return model.AlertIntegration{}, err
	}

	updated, err := loadAlertIntegrationTx(ctx, tx, id)
	if err != nil {
		return model.AlertIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.AlertIntegration{}, fmt.Errorf("commit update alert integration tx: %w", err)
	}
	return updated, nil
}

func (r *AlertIntegrationRepository) DeleteAlertIntegrationWithAudit(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete alert integration tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `select 1 from alert_integrations where id = ? for update`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrAlertIntegrationNotFound
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from alert_integrations where id = ?`, id); err != nil {
		if classified := classifyAlertIntegrationErr(err); classified != nil {
			return classified
		}
		return fmt.Errorf("delete alert integration: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "alertIntegration.id", Operation: model.AuditChangeRemove, Before: id},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "alert_integration.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *AlertIntegrationRepository) RotateAlertIntegrationSecretWithAudit(
	ctx context.Context,
	actorUserID, id uint64,
	secretSHA256 [32]byte,
	secretCiphertext string,
) (model.AlertIntegration, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AlertIntegration{}, fmt.Errorf("begin rotate alert integration secret tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `select 1 from alert_integrations where id = ? for update`, id).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.AlertIntegration{}, service.ErrAlertIntegrationNotFound
		}
		return model.AlertIntegration{}, err
	}
	var cipherArg any
	if secretCiphertext != "" {
		cipherArg = secretCiphertext
	}
	if _, err := tx.ExecContext(ctx, `
		update alert_integrations
		set secret_sha256 = ?, secret_ciphertext = ?, updated_by_user_id = ?
		where id = ?
	`, secretSHA256[:], cipherArg, actorUserID, id); err != nil {
		return model.AlertIntegration{}, fmt.Errorf("rotate alert integration secret: %w", err)
	}
	changes := []model.AuditChange{
		{Field: "alertIntegration.id", Operation: model.AuditChangeUpdate, After: id},
		{Field: "alertIntegration.secretRotated", Operation: model.AuditChangeUpdate, After: true},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, nil, "alert_integration.secret_rotated", changes); err != nil {
		return model.AlertIntegration{}, err
	}
	updated, err := loadAlertIntegrationTx(ctx, tx, id)
	if err != nil {
		return model.AlertIntegration{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.AlertIntegration{}, fmt.Errorf("commit rotate alert integration secret tx: %w", err)
	}
	return updated, nil
}

const alertSilenceSelectCols = `
	s.id, s.kind, s.name, s.reason, s.scope_environment_id, s.scope_owner_id,
	s.team_id, s.resource_id, s.severity, s.matchers_json, s.starts_at, s.ends_at,
	s.created_by_user_id, s.approved_by_user_id, s.expired_by_user_id, s.expired_at, s.created_at
`

func (r *AlertIntegrationRepository) ListActiveSilencesAt(ctx context.Context, now time.Time) ([]model.AlertSilence, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	rows, err := r.db.QueryContext(ctx, `
		select `+alertSilenceSelectCols+`
		from alert_silences s
		where s.kind = 'silence' and s.expired_at is null and s.starts_at <= ? and s.ends_at > ?
		order by s.id asc
	`, nowUTC, nowUTC)
	if err != nil {
		return nil, fmt.Errorf("list active alert silences: %w", err)
	}
	defer rows.Close()

	items := make([]model.AlertSilence, 0)
	for rows.Next() {
		item, err := scanAlertSilence(rows, nowUTC)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *AlertIntegrationRepository) ListAlertSilences(ctx context.Context, includeExpired bool, now time.Time) ([]model.AlertSilence, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	var conds []string
	var args []any

	if !includeExpired {
		conds = append(conds, "s.expired_at is null and s.ends_at > ?")
		args = append(args, nowUTC)
	}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "s.scope_environment_id", "s.scope_owner_id", "s.team_id"); restricted {
		conds = append(conds, pred)
		args = append(args, predArgs...)
	}

	query := `select ` + alertSilenceSelectCols + ` from alert_silences s`
	if len(conds) > 0 {
		query += " where " + strings.Join(conds, " and ")
	}
	query += " order by s.id desc limit 200"

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list alert silences: %w", err)
	}
	defer rows.Close()

	items := make([]model.AlertSilence, 0)
	for rows.Next() {
		item, err := scanAlertSilence(rows, nowUTC)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *AlertIntegrationRepository) CreateAlertSilenceWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.AlertSilenceCreateRequest,
	now time.Time,
) (model.AlertSilence, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.AlertSilence{}, fmt.Errorf("begin create alert silence tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	scopeEnvID := req.ScopeEnvironmentID
	scopeOwnerID := req.ScopeOwnerID

	if req.ResourceID != nil {
		resQuery := `select r.environment_id, r.owner_id from resources r where r.id = ? and r.archived_at is null`
		resArgs := []any{*req.ResourceID}
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			resQuery += " and (" + pred + ")"
			resArgs = append(resArgs, predArgs...)
		}
		var rEnv, rOwner uint64
		if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&rEnv, &rOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.AlertSilence{}, service.ErrResourceNotFound
			}
			return model.AlertSilence{}, err
		}
		// Copy resource's environment & owner into denormalized scope columns.
		if scopeEnvID != nil && *scopeEnvID != rEnv {
			return model.AlertSilence{}, fmt.Errorf("%w: scopeEnvironmentId does not match resource environment", service.ErrValidationFailed)
		}
		if scopeOwnerID != nil && *scopeOwnerID != rOwner {
			return model.AlertSilence{}, fmt.Errorf("%w: scopeOwnerId does not match resource owner", service.ErrValidationFailed)
		}
		scopeEnvID = &rEnv
		scopeOwnerID = &rOwner
	}

	if err := validateIntegrationRefsTx(ctx, tx, scopeEnvID, scopeOwnerID, nil, req.TeamID); err != nil {
		return model.AlertSilence{}, err
	}
	if req.TeamID != nil {
		var teamOwner sql.Null[uint64]
		if err := tx.QueryRowContext(ctx, `select owner_id from teams where id = ? and archived_at is null`, *req.TeamID).Scan(&teamOwner); err == nil && teamOwner.Valid {
			v := teamOwner.V
			if scopeOwnerID != nil && *scopeOwnerID != v {
				return model.AlertSilence{}, fmt.Errorf("%w: scopeOwnerId does not match team owner", service.ErrValidationFailed)
			}
			if scopeOwnerID == nil {
				scopeOwnerID = &v
			}
		}
	}
	// [W1-P0-3]: Enforce strict AccessScope rule containment on resolved (env, owner)
	// whenever caller supplied env/owner or omitted both teamId and resourceId.
	if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
		if req.TeamID != nil && !scope.HasTeam(*req.TeamID) {
			return model.AlertSilence{}, service.ErrAlertSilenceNotFound
		}
		if req.ResourceID == nil && (req.TeamID == nil || req.ScopeEnvironmentID != nil || req.ScopeOwnerID != nil) {
			if !scope.AllowsExplicitScopeDimensions(scopeEnvID, scopeOwnerID) {
				return model.AlertSilence{}, service.ErrQueryCredentialForbidden
			}
		}
	}

	var sevArg, matchersArg any
	if req.Severity != nil {
		sevArg = *req.Severity
	}
	if len(req.Matchers) > 0 {
		raw, err := json.Marshal(req.Matchers)
		if err != nil {
			return model.AlertSilence{}, err
		}
		matchersArg = string(raw)
	}

	startsAt := now.UTC().Truncate(time.Microsecond)
	if req.StartsAt != nil && !req.StartsAt.IsZero() {
		startsAt = req.StartsAt.UTC().Truncate(time.Microsecond)
	}
	endsAt := req.EndsAt.UTC().Truncate(time.Microsecond)

	res, err := tx.ExecContext(ctx, `
		insert into alert_silences (
			kind, name, reason, scope_environment_id, scope_owner_id, team_id, resource_id,
			severity, matchers_json, starts_at, ends_at, created_by_user_id
		) values ('silence', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, req.Name, req.Reason, nullableUint64Ptr(scopeEnvID), nullableUint64Ptr(scopeOwnerID),
		nullableUint64Ptr(req.TeamID), nullableUint64Ptr(req.ResourceID),
		sevArg, matchersArg, startsAt, endsAt, actorUserID)
	if err != nil {
		return model.AlertSilence{}, fmt.Errorf("insert alert silence: %w", err)
	}
	insertedID, err := res.LastInsertId()
	if err != nil {
		return model.AlertSilence{}, err
	}
	silenceID := uint64(insertedID)

	changes := []model.AuditChange{
		{Field: "alertSilence.id", Operation: model.AuditChangeAdd, After: silenceID},
		{Field: "alertSilence.name", Operation: model.AuditChangeAdd, After: req.Name},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, req.ResourceID, "alert_silence.created", changes); err != nil {
		return model.AlertSilence{}, err
	}

	created, err := scanAlertSilence(tx.QueryRowContext(ctx, `select `+alertSilenceSelectCols+` from alert_silences s where s.id = ?`, silenceID), now.UTC())
	if err != nil {
		return model.AlertSilence{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.AlertSilence{}, fmt.Errorf("commit create alert silence tx: %w", err)
	}
	return created, nil
}

func (r *AlertIntegrationRepository) ExpireAlertSilenceWithAudit(ctx context.Context, actorUserID, id uint64, now time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin expire alert silence tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	query := `select s.id, s.resource_id, s.expired_at from alert_silences s where s.id = ?`
	args := []any{id}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "s.scope_environment_id", "s.scope_owner_id", "s.team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " for update"

	var silenceID uint64
	var resID sql.Null[uint64]
	var expiredAt sql.NullTime
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&silenceID, &resID, &expiredAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrAlertSilenceNotFound
		}
		return err
	}

	if !expiredAt.Valid {
		nowUTC := now.UTC().Truncate(time.Microsecond)
		if _, err := tx.ExecContext(ctx, `
			update alert_silences
			set expired_at = ?, expired_by_user_id = ?
			where id = ?
		`, nowUTC, actorUserID, silenceID); err != nil {
			return fmt.Errorf("expire alert silence: %w", err)
		}
		changes := []model.AuditChange{
			{Field: "alertSilence.id", Operation: model.AuditChangeUpdate, After: silenceID},
			{Field: "alertSilence.expired", Operation: model.AuditChangeUpdate, Before: false, After: true},
		}
		if err := insertOperationalAuditTx(ctx, tx, actorUserID, nullUint64ToPtr(resID), "alert_silence.expired", changes); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func validateIntegrationRefsTx(ctx context.Context, tx *sql.Tx, allowEnvID, allowOwnerID, defEnvID, defTeamID *uint64) error {
	for _, envPtr := range []*uint64{allowEnvID, defEnvID} {
		if envPtr != nil {
			ok, err := rowExistsByID(ctx, tx, `select 1 from environments where id = ?`, *envPtr)
			if err != nil {
				return err
			}
			if !ok {
				return service.ErrEnvironmentNotFound
			}
		}
	}
	if allowOwnerID != nil {
		ok, err := rowExistsByID(ctx, tx, `select 1 from owners where id = ?`, *allowOwnerID)
		if err != nil {
			return err
		}
		if !ok {
			return service.ErrOwnerNotFound
		}
	}
	if defTeamID != nil {
		ok, err := rowExistsByID(ctx, tx, `select 1 from teams where id = ? and archived_at is null`, *defTeamID)
		if err != nil {
			return err
		}
		if !ok {
			return service.ErrTeamNotFound
		}
	}
	return nil
}

func loadAlertIntegrationTx(ctx context.Context, tx *sql.Tx, id uint64) (model.AlertIntegration, error) {
	return scanAlertIntegration(tx.QueryRowContext(ctx, `select `+alertIntegrationSelectCols+` from alert_integrations where id = ?`, id))
}

type alertRowScanner interface {
	Scan(dest ...any) error
}

func scanAlertIntegration(s alertRowScanner) (model.AlertIntegration, error) {
	var item model.AlertIntegration
	var extSys sql.NullString
	var allowEnv, allowOwner, defEnv, defTeam, updatedBy sql.Null[uint64]
	var lastIngested sql.NullTime
	if err := s.Scan(
		&item.ID, &item.IntegrationKey, &item.Name, &item.Provider, &item.HMACEnabled, &extSys,
		&allowEnv, &allowOwner, &defEnv, &defTeam,
		&item.MaxPriority, &item.IsActive, &item.CreatedByUserID, &updatedBy,
		&lastIngested, &item.CreatedAt, &item.UpdatedAt,
	); err != nil {
		return model.AlertIntegration{}, err
	}
	item.IntakePath = model.AlertIntakePath(item.IntegrationKey)
	item.ExternalSystem = nullStringToPtr(extSys)
	item.AllowedEnvironmentID = nullUint64ToPtr(allowEnv)
	item.AllowedOwnerID = nullUint64ToPtr(allowOwner)
	item.DefaultEnvironmentID = nullUint64ToPtr(defEnv)
	item.DefaultTeamID = nullUint64ToPtr(defTeam)
	item.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	item.LastIngestedAt = nullTimeToPtr(lastIngested)
	item.CreatedAt = item.CreatedAt.UTC()
	item.UpdatedAt = item.UpdatedAt.UTC()
	return item, nil
}

func scanAlertIntegrationRecord(s alertRowScanner) (model.AlertIntegrationRecord, error) {
	var rec model.AlertIntegrationRecord
	var digestBytes []byte
	var extSys sql.NullString
	var allowEnv, allowOwner, defEnv, defTeam, updatedBy sql.Null[uint64]
	var lastIngested sql.NullTime
	if err := s.Scan(
		&rec.ID, &rec.IntegrationKey, &rec.Name, &rec.Provider, &digestBytes, &rec.HMACEnabled, &rec.SecretCiphertext,
		&extSys, &allowEnv, &allowOwner, &defEnv, &defTeam,
		&rec.MaxPriority, &rec.IsActive, &rec.CreatedByUserID, &updatedBy,
		&lastIngested, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return model.AlertIntegrationRecord{}, err
	}
	copy(rec.SecretSHA256[:], digestBytes)
	rec.IntakePath = model.AlertIntakePath(rec.IntegrationKey)
	rec.ExternalSystem = nullStringToPtr(extSys)
	rec.AllowedEnvironmentID = nullUint64ToPtr(allowEnv)
	rec.AllowedOwnerID = nullUint64ToPtr(allowOwner)
	rec.DefaultEnvironmentID = nullUint64ToPtr(defEnv)
	rec.DefaultTeamID = nullUint64ToPtr(defTeam)
	rec.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	rec.LastIngestedAt = nullTimeToPtr(lastIngested)
	rec.CreatedAt = rec.CreatedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, nil
}

func scanAlertSilence(s alertRowScanner, now time.Time) (model.AlertSilence, error) {
	var item model.AlertSilence
	var scopeEnv, scopeOwner, teamID, resID, approvedBy, expiredBy sql.Null[uint64]
	var sev, matchersRaw sql.NullString
	var expiredAt sql.NullTime
	if err := s.Scan(
		&item.ID, &item.Kind, &item.Name, &item.Reason, &scopeEnv, &scopeOwner,
		&teamID, &resID, &sev, &matchersRaw, &item.StartsAt, &item.EndsAt,
		&item.CreatedByUserID, &approvedBy, &expiredBy, &expiredAt, &item.CreatedAt,
	); err != nil {
		return model.AlertSilence{}, err
	}
	item.ScopeEnvironmentID = nullUint64ToPtr(scopeEnv)
	item.ScopeOwnerID = nullUint64ToPtr(scopeOwner)
	item.TeamID = nullUint64ToPtr(teamID)
	item.ResourceID = nullUint64ToPtr(resID)
	item.Severity = nullStringToPtr(sev)
	item.ApprovedByUserID = nullUint64ToPtr(approvedBy)
	item.ExpiredByUserID = nullUint64ToPtr(expiredBy)
	item.ExpiredAt = nullTimeToPtr(expiredAt)
	item.Matchers = map[string]string{}
	if matchersRaw.Valid && strings.TrimSpace(matchersRaw.String) != "" {
		_ = json.Unmarshal([]byte(matchersRaw.String), &item.Matchers)
		if item.Matchers == nil {
			item.Matchers = map[string]string{}
		}
	}
	item.StartsAt = item.StartsAt.UTC()
	item.EndsAt = item.EndsAt.UTC()
	item.CreatedAt = item.CreatedAt.UTC()
	item.Active = item.ExpiredAt == nil && !item.StartsAt.After(now) && item.EndsAt.After(now)
	return item, nil
}

func classifyAlertIntegrationErr(err error) error {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return nil
	}
	switch me.Number {
	case 1062:
		if strings.Contains(me.Message, "uk_alert_integrations_key") {
			return service.ErrAlertIntegrationKeyConflict
		}
		return service.ErrConflict
	case 1451:
		return service.ErrAlertIntegrationInUse
	default:
		return nil
	}
}

func insertOperationalAuditTx(ctx context.Context, tx *sql.Tx, actorUserID uint64, targetResourceID *uint64, eventType string, changes []model.AuditChange) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal %s audit changes: %w", eventType, err)
		}
		encoded = string(raw)
	}
	_, err := tx.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, ?, ?, 'succeeded', ?, utc_timestamp())
	`, nullableActorID(actorUserID), nullableUint64Ptr(targetResourceID), eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", eventType, err)
	}
	return nil
}

var _ service.AlertIntegrationRepository = (*AlertIntegrationRepository)(nil)
