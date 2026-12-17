package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqllint"
)

// SQLAuditRuleRepository reads and persists per-environment SQL audit rule
// overrides directly on live MySQL (never RCU-cached) so policy tightening
// takes effect with 0 ms staleness across replicas.
type SQLAuditRuleRepository struct {
	db *sql.DB
}

// NewSQLAuditRuleRepository constructs a MySQL-backed SQLAuditRuleRepository.
func NewSQLAuditRuleRepository(db *sql.DB) *SQLAuditRuleRepository {
	return &SQLAuditRuleRepository{db: db}
}

// GetEnvironmentName resolves the display name of an environment by ID or
// returns service.ErrEnvironmentNotFound.
func (r *SQLAuditRuleRepository) GetEnvironmentName(ctx context.Context, environmentID uint64) (string, error) {
	if r == nil || r.db == nil {
		return "", service.ErrEnvironmentNotFound
	}
	var name string
	err := r.db.QueryRowContext(ctx, `SELECT name FROM environments WHERE id = ?`, environmentID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", service.ErrEnvironmentNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup environment %d: %w", environmentID, err)
	}
	return name, nil
}

// ListSQLAuditRulePolicies returns stored overrides for the given environment IDs.
func (r *SQLAuditRuleRepository) ListSQLAuditRulePolicies(ctx context.Context, environmentIDs []uint64) ([]model.SQLAuditRulePolicyRecord, error) {
	if r == nil || r.db == nil || len(environmentIDs) == 0 {
		return []model.SQLAuditRulePolicyRecord{}, nil
	}
	placeholders := make([]string, len(environmentIDs))
	args := make([]any, len(environmentIDs))
	for i, id := range environmentIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := fmt.Sprintf(`
		SELECT environment_id, rule_code, enabled, severity, threshold_int, updated_by_user_id, updated_at
		FROM sql_audit_rule_policies
		WHERE environment_id IN (%s)
		ORDER BY environment_id ASC, rule_code ASC
	`, strings.Join(placeholders, ","))
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sql audit rule policies: %w", err)
	}
	defer rows.Close()

	out := make([]model.SQLAuditRulePolicyRecord, 0)
	for rows.Next() {
		var (
			rec       model.SQLAuditRulePolicyRecord
			enabled   int
			thresh    sql.NullInt64
			updatedBy sql.Null[uint64]
		)
		if scanErr := rows.Scan(&rec.EnvironmentID, &rec.RuleCode, &enabled, &rec.Severity, &thresh, &updatedBy, &rec.UpdatedAt); scanErr != nil {
			return nil, fmt.Errorf("scan sql audit rule policy: %w", scanErr)
		}
		rec.Enabled = enabled != 0
		if thresh.Valid {
			v := int(thresh.Int64)
			rec.ThresholdInt = &v
		}
		if updatedBy.Valid {
			v := updatedBy.V
			rec.UpdatedByUserID = &v
		}
		rec.UpdatedAt = rec.UpdatedAt.UTC()
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sql audit rule policies: %w", err)
	}
	return out, nil
}

// UpsertSQLAuditRulePoliciesWithAudit atomically upserts rule overrides for
// environmentID and writes a sql_audit_rules.updated audit event.
func (r *SQLAuditRuleRepository) UpsertSQLAuditRulePoliciesWithAudit(
	ctx context.Context,
	actorUserID uint64,
	environmentID uint64,
	envName string,
	overrides []sqllint.RuleOverride,
) error {
	if r == nil || r.db == nil {
		return errors.New("sql audit rule repository db is nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin upsert sql audit rule policies tx: %w", err)
	}
	defer tx.Rollback()

	if environmentID > 0 {
		var liveName string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM environments WHERE id = ?`, environmentID).Scan(&liveName); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return service.ErrEnvironmentNotFound
			}
			return fmt.Errorf("verify environment %d: %w", environmentID, err)
		}
		envName = liveName
	}

	changes := make([]model.AuditChange, 0, len(overrides)+1)
	changes = append(changes, model.AuditChange{
		Field:     "sqlAuditRules.environment",
		Operation: model.AuditChangeUpdate,
		After: map[string]any{
			"environmentId":   environmentID,
			"environmentName": envName,
		},
	})

	for _, ov := range overrides {
		var threshArg any
		if ov.ThresholdInt != nil {
			threshArg = *ov.ThresholdInt
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sql_audit_rule_policies (
				environment_id, rule_code, enabled, severity, threshold_int, updated_by_user_id, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP(3))
			ON DUPLICATE KEY UPDATE
				enabled = VALUES(enabled),
				severity = VALUES(severity),
				threshold_int = VALUES(threshold_int),
				updated_by_user_id = VALUES(updated_by_user_id),
				updated_at = CURRENT_TIMESTAMP(3)
		`, environmentID, ov.RuleCode, boolToInt(ov.Enabled), ov.Severity, threshArg, nullableActorID(actorUserID)); err != nil {
			return fmt.Errorf("upsert sql audit rule %s: %w", ov.RuleCode, err)
		}
		after := map[string]any{
			"enabled":  ov.Enabled,
			"severity": ov.Severity,
		}
		if ov.ThresholdInt != nil {
			after["thresholdInt"] = *ov.ThresholdInt
		}
		changes = append(changes, model.AuditChange{
			Field:     "sqlAuditRules." + ov.RuleCode,
			Operation: model.AuditChangeUpdate,
			After:     after,
		})
	}

	encoded, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("marshal sql_audit_rules.updated audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		VALUES (?, NULL, NULL, 'sql_audit_rules.updated', 'succeeded', ?, UTC_TIMESTAMP())
	`, nullableActorID(actorUserID), string(encoded)); err != nil {
		return fmt.Errorf("insert sql_audit_rules.updated audit event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit upsert sql audit rule policies tx: %w", err)
	}
	return nil
}

// ReplaceSQLAuditRulePoliciesWithAudit atomically deletes all stored overrides
// for environmentID, inserts preset overrides (if any), and writes a
// sql_audit_rules.reset audit event.
func (r *SQLAuditRuleRepository) ReplaceSQLAuditRulePoliciesWithAudit(
	ctx context.Context,
	actorUserID uint64,
	environmentID uint64,
	envName string,
	preset string,
	overrides []sqllint.RuleOverride,
) error {
	if r == nil || r.db == nil {
		return errors.New("sql audit rule repository db is nil")
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin reset sql audit rule policies tx: %w", err)
	}
	defer tx.Rollback()

	if environmentID > 0 {
		var liveName string
		if err := tx.QueryRowContext(ctx, `SELECT name FROM environments WHERE id = ?`, environmentID).Scan(&liveName); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return service.ErrEnvironmentNotFound
			}
			return fmt.Errorf("verify environment %d: %w", environmentID, err)
		}
		envName = liveName
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM sql_audit_rule_policies WHERE environment_id = ?`, environmentID); err != nil {
		return fmt.Errorf("delete existing sql audit rule policies for env %d: %w", environmentID, err)
	}

	for _, ov := range overrides {
		var threshArg any
		if ov.ThresholdInt != nil {
			threshArg = *ov.ThresholdInt
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sql_audit_rule_policies (
				environment_id, rule_code, enabled, severity, threshold_int, updated_by_user_id, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP(3))
		`, environmentID, ov.RuleCode, boolToInt(ov.Enabled), ov.Severity, threshArg, nullableActorID(actorUserID)); err != nil {
			return fmt.Errorf("insert preset rule %s: %w", ov.RuleCode, err)
		}
	}

	changes := []model.AuditChange{
		{
			Field:     "sqlAuditRules.preset",
			Operation: model.AuditChangeUpdate,
			After: map[string]any{
				"environmentId":   environmentID,
				"environmentName": envName,
				"preset":          preset,
				"overrideCount":   len(overrides),
			},
		},
	}
	encoded, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("marshal sql_audit_rules.reset audit changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		VALUES (?, NULL, NULL, 'sql_audit_rules.reset', 'succeeded', ?, UTC_TIMESTAMP())
	`, nullableActorID(actorUserID), string(encoded)); err != nil {
		return fmt.Errorf("insert sql_audit_rules.reset audit event: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit reset sql audit rule policies tx: %w", err)
	}
	return nil
}

var _ service.SQLAuditRuleRepository = (*SQLAuditRuleRepository)(nil)
