package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type lockedScheduledJob struct {
	model.ScheduledJob
	PendingTriggerByUserID *uint64
	LeaseExpiresAt         *time.Time
}

const mysqlUTCDateTimeLayout = "2006-01-02 15:04:05.000000"

func formatMySQLUTC(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(mysqlUTCDateTimeLayout)
}

func parseMySQLUTCString(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	for _, layout := range []string{mysqlUTCDateTimeLayout, "2006-01-02 15:04:05"} {
		if parsed, err := time.ParseInLocation(layout, trimmed, time.UTC); err == nil {
			return parsed.UTC().Truncate(time.Microsecond), nil
		}
	}
	return time.Time{}, fmt.Errorf("parse MySQL UTC datetime %q", raw)
}

func parseNullMySQLUTCString(raw sql.NullString) (*time.Time, error) {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil, nil
	}
	t, err := parseMySQLUTCString(raw.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func queryDBUTCNowTx(ctx context.Context, q sqlQuerier) (time.Time, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `select date_format(utc_timestamp(6), '%Y-%m-%d %H:%i:%s.%f')`).Scan(&raw); err != nil {
		return time.Time{}, fmt.Errorf("query db utc_timestamp(6): %w", err)
	}
	return parseMySQLUTCString(raw)
}

func computeCronNextUTC(
	cronExpr, tzName, jobKind string,
	dbNowUTC, prevSlotUTC time.Time,
	enforceMinCadence bool,
) (time.Time, error) {
	_, loc, tzErr := model.ValidateIANAName(tzName)
	if tzErr != nil {
		return time.Time{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, tzErr)
	}
	sched, err := model.ParseCronSchedule(cronExpr)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, err)
	}
	if enforceMinCadence && !prevSlotUTC.IsZero() {
		minCadence := model.MinCadenceForScheduledJobKind(jobKind)
		next, nErr := sched.NextMinCadence(dbNowUTC, prevSlotUTC, loc, minCadence)
		if nErr != nil {
			return time.Time{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, nErr)
		}
		return next.UTC().Truncate(time.Microsecond), nil
	}
	next, err := sched.Next(dbNowUTC, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", service.ErrValidationFailed, err)
	}
	return next.UTC().Truncate(time.Microsecond), nil
}

func scheduledJobVisibilityPredicate(ctx context.Context, actor service.AuthenticatedUser) ([]string, []any) {
	var conds []string
	var args []any
	if actor.Role != "admin" {
		// Global scheduled jobs (e.g. expiry_radar_sweep) are admin-only (ADR-4).
		conds = append(conds, "j.is_global = 0")
	}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "j.scope_environment_id", "j.scope_owner_id", "j.owning_team_id"); restricted {
		conds = append(conds, "("+pred+")")
		args = append(args, predArgs...)
	}
	return conds, args
}

func lockVisibleScheduledJobTx(ctx context.Context, tx *sql.Tx, actor service.AuthenticatedUser, id uint64) (lockedScheduledJob, error) {
	conds, args := scheduledJobVisibilityPredicate(ctx, actor)
	conds = append(conds, "j.id = ?")
	args = append(args, id)

	var (
		j              model.ScheduledJob
		enabledInt     int
		isGlobalInt    int
		scopeEnvID     sql.Null[uint64]
		scopeOwnerID   sql.Null[uint64]
		owningTeamID   sql.Null[uint64]
		envName        sql.NullString
		envTier        sql.NullString
		teamName       sql.NullString
		configRaw      []byte
		nextRunAtRaw   string
		lastRunID      sql.Null[uint64]
		lastRunAtRaw   sql.NullString
		lastRunStatus  sql.NullString
		lastRunDurMs   sql.NullInt64
		lastErr        sql.NullString
		updatedBy      sql.Null[uint64]
		createdAtRaw   string
		updatedAtRaw   string
		pendingTrigger sql.Null[uint64]
		leaseExpRaw    sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		select `+scheduledJobSelectCols+`, j.pending_trigger_by_user_id, date_format(j.lease_expires_at, '%Y-%m-%d %H:%i:%s.%f')`+scheduledJobFrom+`
		where `+strings.Join(conds, " and ")+`
		for update of j
	`, args...).Scan(
		&j.ID, &j.Name, &j.Description, &j.JobKind, &j.CronExpr, &j.Timezone,
		&enabledInt, &isGlobalInt, &scopeEnvID, &scopeOwnerID, &owningTeamID,
		&envName, &envTier, &teamName,
		&configRaw, &j.Status, &nextRunAtRaw,
		&lastRunID, &lastRunAtRaw, &lastRunStatus, &lastRunDurMs, &lastErr,
		&j.Version, &j.CreatedByUserID, &updatedBy, &createdAtRaw, &updatedAtRaw,
		&pendingTrigger, &leaseExpRaw,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return lockedScheduledJob{}, service.ErrScheduledJobNotFound
		}
		return lockedScheduledJob{}, fmt.Errorf("lock scheduled job %d: %w", id, err)
	}
	if err := populateScheduledJobFields(&j, enabledInt, isGlobalInt, scopeEnvID, scopeOwnerID, owningTeamID,
		envName, envTier, teamName, configRaw, nextRunAtRaw, lastRunID, lastRunAtRaw, lastRunStatus, lastRunDurMs, lastErr, updatedBy, createdAtRaw, updatedAtRaw); err != nil {
		return lockedScheduledJob{}, err
	}

	leaseExpPtr, err := parseNullMySQLUTCString(leaseExpRaw)
	if err != nil {
		return lockedScheduledJob{}, err
	}
	return lockedScheduledJob{
		ScheduledJob:           j,
		PendingTriggerByUserID: nullUint64ToPtr(pendingTrigger),
		LeaseExpiresAt:         leaseExpPtr,
	}, nil
}

// enforceScheduledJobMutationAuthTx enforces write authority on a locked
// scheduled job independently of team-based read visibility (Astra P1-2):
//   - global, expiry_radar_sweep, and production/unbounded-tier jobs require admin + prod MFA;
//   - for restricted callers on resource-bound jobs, explicit resource scope
//     containment (scope.Rules) AND team membership are re-verified on the locked row.
func enforceScheduledJobMutationAuthTx(ctx context.Context, tx *sql.Tx, actor service.AuthenticatedUser, job model.ScheduledJob) error {
	if job.IsGlobal || job.JobKind == model.ScheduledJobKindExpiryRadarSweep {
		if actor.Role != "admin" {
			return service.ErrQueryCredentialForbidden
		}
		return service.RequireMFAForProductionTier(ctx, nil)
	}
	tier := job.EnvironmentTier
	if tier == nil && job.ScopeEnvironmentID != nil {
		var err error
		tier, err = loadEnvironmentTierTx(ctx, tx, job.ScopeEnvironmentID)
		if err != nil {
			return err
		}
	}
	if isProdOrGlobalTier(tier) {
		if actor.Role != "admin" {
			return service.ErrQueryCredentialForbidden
		}
		return service.RequireMFAForProductionTier(ctx, tier)
	}
	if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && scope.IsRestricted() {
		if job.OwningTeamID != nil && !scope.HasTeam(*job.OwningTeamID) {
			return service.ErrQueryCredentialForbidden
		}
		if !scope.AllowsExplicitScopeDimensions(job.ScopeEnvironmentID, job.ScopeOwnerID) {
			return service.ErrQueryCredentialForbidden
		}
	}
	return nil
}

// validateAndPinRunbookDryRunConfigTx validates a runbook_dry_run configJson
// against live scope/RBAC/MFA, verifies publication against the exact version
// (pinning published_version when omitted), and checks bound non-SOP target
// availability and enabled state (Astra P2-12 / Internal P2-5).
func validateAndPinRunbookDryRunConfigTx(
	ctx context.Context,
	tx *sql.Tx,
	actor service.AuthenticatedUser,
	canonicalConfig string,
	isGlobal bool,
	resolved resolvedGovernanceScope,
) (string, error) {
	var cfg model.RunbookDryRunJobConfig
	if err := json.Unmarshal([]byte(canonicalConfig), &cfg); err != nil {
		return "", fmt.Errorf("%w: invalid runbook_dry_run configJson", service.ErrValidationFailed)
	}
	rbQuery := `
		select rb.status, rb.published_version, rb.scope_environment_id, rb.scope_owner_id, rb.owning_team_id, e.tier
		from runbooks rb
		left join environments e on e.id = rb.scope_environment_id
		where rb.id = ?
	`
	rbArgs := []any{cfg.RunbookID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "rb.scope_environment_id", "rb.scope_owner_id", "rb.owning_team_id"); restricted {
		rbQuery += " and (" + pred + ")"
		rbArgs = append(rbArgs, predArgs...)
	}
	var (
		status    string
		pubVer    sql.NullInt64
		rbEnvID   sql.Null[uint64]
		rbOwnerID sql.Null[uint64]
		rbTeamID  sql.Null[uint64]
		rbEnvTier sql.NullString
	)
	if err := tx.QueryRowContext(ctx, rbQuery, rbArgs...).Scan(&status, &pubVer, &rbEnvID, &rbOwnerID, &rbTeamID, &rbEnvTier); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", service.ErrRunbookNotFound
		}
		return "", fmt.Errorf("validate runbook_dry_run runbook: %w", err)
	}
	if status != model.RunbookStatusPublished || !pubVer.Valid || pubVer.Int64 <= 0 {
		return "", service.ErrRunbookNotPublished
	}
	pinnedVer := uint32(pubVer.Int64)
	if cfg.Version != nil {
		if *cfg.Version != pinnedVer {
			return "", service.ErrRunbookNotPublished
		}
	} else {
		cfg.Version = &pinnedVer
	}

	var (
		actionKind string
		targetID   sql.Null[uint64]
	)
	if err := tx.QueryRowContext(ctx, `
		select action_kind, target_id
		from runbook_versions
		where runbook_id = ? and version = ?
	`, cfg.RunbookID, *cfg.Version).Scan(&actionKind, &targetID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", service.ErrRunbookNotPublished
		}
		return "", fmt.Errorf("validate runbook_dry_run version: %w", err)
	}

	if actionKind != model.RunbookActionSOPOnly && targetID.Valid {
		var (
			targetEnabled int
			targetEnvTier sql.NullString
		)
		if err := tx.QueryRowContext(ctx, `
			select rt.enabled, e.tier
			from runbook_targets rt
			left join environments e on e.id = rt.scope_environment_id
			where rt.id = ?
		`, targetID.V).Scan(&targetEnabled, &targetEnvTier); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", service.ErrRunbookTargetNotFound
			}
			return "", fmt.Errorf("validate runbook_dry_run target: %w", err)
		}
		if targetEnabled == 0 {
			return "", service.ErrRunbookTargetDisabled
		}
		var targetTierPtr *string
		if targetEnvTier.Valid {
			v := targetEnvTier.String
			targetTierPtr = &v
		}
		if isProdOrGlobalTier(targetTierPtr) {
			if actor.Role != "admin" {
				return "", service.ErrQueryCredentialForbidden
			}
			if err := service.RequireMFAForProductionTier(ctx, targetTierPtr); err != nil {
				return "", err
			}
		}
	}

	var tierPtr *string
	if rbEnvTier.Valid {
		v := rbEnvTier.String
		tierPtr = &v
	}
	if isProdOrGlobalTier(tierPtr) {
		if actor.Role != "admin" {
			return "", service.ErrQueryCredentialForbidden
		}
		if err := service.RequireMFAForProductionTier(ctx, tierPtr); err != nil {
			return "", err
		}
	}
	if !isGlobal {
		if rbEnvID.Valid && resolved.EnvironmentID != nil && rbEnvID.V != *resolved.EnvironmentID {
			return "", fmt.Errorf("%w: job scopeEnvironmentId conflicts with runbook scope", service.ErrValidationFailed)
		}
		if rbOwnerID.Valid && resolved.OwnerID != nil && rbOwnerID.V != *resolved.OwnerID {
			return "", fmt.Errorf("%w: job scopeOwnerId conflicts with runbook scope", service.ErrValidationFailed)
		}
		if rbTeamID.Valid && resolved.TeamID != nil && rbTeamID.V != *resolved.TeamID {
			return "", fmt.Errorf("%w: job owningTeamId conflicts with runbook scope", service.ErrValidationFailed)
		}
	}
	if cfg.ResourceID != nil {
		resQuery := `select r.environment_id, r.owner_id from resources r where r.id = ? and r.archived_at is null`
		resArgs := []any{*cfg.ResourceID}
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			resQuery += " and (" + pred + ")"
			resArgs = append(resArgs, predArgs...)
		}
		var rEnv uint64
		var rOwner sql.Null[uint64]
		if err := tx.QueryRowContext(ctx, resQuery, resArgs...).Scan(&rEnv, &rOwner); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", service.ErrResourceNotFound
			}
			return "", fmt.Errorf("validate runbook_dry_run resource: %w", err)
		}
		if !isGlobal {
			if resolved.EnvironmentID != nil && *resolved.EnvironmentID != rEnv {
				return "", fmt.Errorf("%w: configJson.resourceId is outside job environment scope", service.ErrValidationFailed)
			}
			if resolved.OwnerID != nil && (!rOwner.Valid || rOwner.V != *resolved.OwnerID) {
				return "", fmt.Errorf("%w: configJson.resourceId is outside job owner scope", service.ErrValidationFailed)
			}
		}
	}
	pinnedBytes, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal pinned runbook_dry_run configJson: %w", err)
	}
	return string(pinnedBytes), nil
}

func scanScheduledJob(s interface{ Scan(...any) error }) (model.ScheduledJob, error) {
	var (
		j             model.ScheduledJob
		enabledInt    int
		isGlobalInt   int
		scopeEnvID    sql.Null[uint64]
		scopeOwnerID  sql.Null[uint64]
		owningTeamID  sql.Null[uint64]
		envName       sql.NullString
		envTier       sql.NullString
		teamName      sql.NullString
		configRaw     []byte
		nextRunAtRaw  string
		lastRunID     sql.Null[uint64]
		lastRunAtRaw  sql.NullString
		lastRunStatus sql.NullString
		lastRunDurMs  sql.NullInt64
		lastErr       sql.NullString
		updatedBy     sql.Null[uint64]
		createdAtRaw  string
		updatedAtRaw  string
	)
	if err := s.Scan(
		&j.ID, &j.Name, &j.Description, &j.JobKind, &j.CronExpr, &j.Timezone,
		&enabledInt, &isGlobalInt, &scopeEnvID, &scopeOwnerID, &owningTeamID,
		&envName, &envTier, &teamName,
		&configRaw, &j.Status, &nextRunAtRaw,
		&lastRunID, &lastRunAtRaw, &lastRunStatus, &lastRunDurMs, &lastErr,
		&j.Version, &j.CreatedByUserID, &updatedBy, &createdAtRaw, &updatedAtRaw,
	); err != nil {
		return model.ScheduledJob{}, err
	}
	if err := populateScheduledJobFields(&j, enabledInt, isGlobalInt, scopeEnvID, scopeOwnerID, owningTeamID,
		envName, envTier, teamName, configRaw, nextRunAtRaw, lastRunID, lastRunAtRaw, lastRunStatus, lastRunDurMs, lastErr, updatedBy, createdAtRaw, updatedAtRaw); err != nil {
		return model.ScheduledJob{}, err
	}
	return j, nil
}

func populateScheduledJobFields(
	j *model.ScheduledJob,
	enabledInt, isGlobalInt int,
	scopeEnvID, scopeOwnerID, owningTeamID sql.Null[uint64],
	envName, envTier, teamName sql.NullString,
	configRaw []byte,
	nextRunAtRaw string,
	lastRunID sql.Null[uint64],
	lastRunAtRaw sql.NullString,
	lastRunStatus sql.NullString,
	lastRunDurMs sql.NullInt64,
	lastErr sql.NullString,
	updatedBy sql.Null[uint64],
	createdAtRaw, updatedAtRaw string,
) error {
	nextRunAt, err := parseMySQLUTCString(nextRunAtRaw)
	if err != nil {
		return err
	}
	createdAt, err := parseMySQLUTCString(createdAtRaw)
	if err != nil {
		return err
	}
	updatedAt, err := parseMySQLUTCString(updatedAtRaw)
	if err != nil {
		return err
	}
	lastRunAtPtr, err := parseNullMySQLUTCString(lastRunAtRaw)
	if err != nil {
		return err
	}

	j.Enabled = enabledInt != 0
	j.IsGlobal = isGlobalInt != 0
	j.ScopeEnvironmentID = nullUint64ToPtr(scopeEnvID)
	j.ScopeOwnerID = nullUint64ToPtr(scopeOwnerID)
	j.OwningTeamID = nullUint64ToPtr(owningTeamID)
	if envName.Valid {
		v := envName.String
		j.EnvironmentName = &v
	}
	if envTier.Valid {
		v := envTier.String
		j.EnvironmentTier = &v
	}
	if teamName.Valid {
		v := teamName.String
		j.TeamName = &v
	}
	if len(configRaw) == 0 {
		j.ConfigJSON = json.RawMessage("{}")
	} else {
		j.ConfigJSON = json.RawMessage(append([]byte(nil), configRaw...))
	}
	j.NextRunAt = nextRunAt
	j.LastRunID = nullUint64ToPtr(lastRunID)
	j.LastRunAt = lastRunAtPtr
	if lastRunStatus.Valid {
		v := lastRunStatus.String
		j.LastRunStatus = &v
	}
	if lastRunDurMs.Valid && lastRunDurMs.Int64 >= 0 {
		v := uint32(lastRunDurMs.Int64)
		j.LastRunDurationMs = &v
	}
	if lastErr.Valid {
		v := lastErr.String
		j.LastError = &v
	}
	j.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	j.CreatedAt = createdAt
	j.UpdatedAt = updatedAt
	return nil
}

func scanScheduledJobRun(s interface{ Scan(...any) error }) (model.ScheduledJobRun, error) {
	var (
		run          model.ScheduledJobRun
		triggeredBy  sql.Null[uint64]
		startedRaw   string
		completedRaw sql.NullString
		durationMs   sql.NullInt64
		summaryRaw   []byte
		errorCode    sql.NullString
		errorSummary sql.NullString
	)
	if err := s.Scan(
		&run.ID, &run.JobID, &run.JobKind, &run.TriggerSource, &triggeredBy, &run.ReplicaID,
		&run.Status, &startedRaw, &completedRaw, &durationMs, &summaryRaw, &errorCode, &errorSummary,
	); err != nil {
		return model.ScheduledJobRun{}, err
	}
	startedAt, err := parseMySQLUTCString(startedRaw)
	if err != nil {
		return model.ScheduledJobRun{}, err
	}
	completedAt, err := parseNullMySQLUTCString(completedRaw)
	if err != nil {
		return model.ScheduledJobRun{}, err
	}
	run.TriggeredByUserID = nullUint64ToPtr(triggeredBy)
	run.StartedAt = startedAt
	run.CompletedAt = completedAt
	if durationMs.Valid && durationMs.Int64 >= 0 {
		v := uint32(durationMs.Int64)
		run.DurationMs = &v
	}
	if len(summaryRaw) > 0 {
		run.SummaryJSON = json.RawMessage(append([]byte(nil), summaryRaw...))
	}
	if errorCode.Valid {
		v := errorCode.String
		run.ErrorCode = &v
	}
	if errorSummary.Valid {
		v := errorSummary.String
		run.ErrorSummary = &v
	}
	return run, nil
}
