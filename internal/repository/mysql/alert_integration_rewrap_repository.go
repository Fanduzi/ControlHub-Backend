package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/fan/controlhub/internal/model"
)

const alertIntegrationVaultRewrappedEvent = "alert_integration.vault_rewrapped"

// AlertIntegrationRewrapRow holds the non-sensitive key and encrypted secret
// ciphertext for one alert_integrations row during lock-free CAS vault rewrap.
type AlertIntegrationRewrapRow struct {
	ID               uint64
	IntegrationKey   string
	SecretCiphertext string
}

// RewrapAlertIntegrationSecretsWithAudit re-encrypts legacy-keyed
// alert_integrations secret_ciphertext values onto primaryKeyID without holding
// InnoDB row locks across KMS crypto RPCs, using per-row optimistic CAS
// (WHERE id = ? AND secret_ciphertext = ?) and writing a counts-only audit event.
func (r *AlertIntegrationRepository) RewrapAlertIntegrationSecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(row AlertIntegrationRewrapRow) (newCiphertext string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, integration_key, secret_ciphertext
		from alert_integrations
		where secret_ciphertext is not null and secret_ciphertext <> ''
		order by id asc
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("list alert integration secrets for rewrap: %w", err)
	}
	var list []AlertIntegrationRewrapRow
	for rows.Next() {
		var row AlertIntegrationRewrapRow
		if scanErr := rows.Scan(&row.ID, &row.IntegrationKey, &row.SecretCiphertext); scanErr != nil {
			_ = rows.Close()
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("scan alert integration secret for rewrap: %w", scanErr)
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("iterate alert integration secrets for rewrap: %w", err)
	}
	if err := rows.Close(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("close alert integration cursor: %w", err)
	}

	res := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(list),
	}
	for _, row := range list {
		newCT, changed, fnErr := rewrapFn(row)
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
				update alert_integrations
				set secret_ciphertext = ?, updated_by_user_id = ?, updated_at = now(6)
				where id = ? and secret_ciphertext = ?
			`, newCT, actorUserID, row.ID, row.SecretCiphertext)
		} else {
			execRes, err = r.db.ExecContext(ctx, `
				update alert_integrations
				set secret_ciphertext = ?, updated_at = now(6)
				where id = ? and secret_ciphertext = ?
			`, newCT, row.ID, row.SecretCiphertext)
		}
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped alert integration %d: %w", row.ID, err)
		}
		affected, err := execRes.RowsAffected()
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("read rewrapped alert integration %d rows affected: %w", row.ID, err)
		}
		if affected == 0 {
			res.SkippedCount++
			continue
		}
		res.RewrappedCount++
	}

	if actorUserID > 0 || res.RewrappedCount > 0 {
		changes := []model.AuditChange{
			{Field: "vault.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "alertIntegration.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "alertIntegration.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "alertIntegration.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertStandaloneVaultAudit(ctx, r.db, actorUserID, alertIntegrationVaultRewrappedEvent, changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	return res, nil
}

func insertStandaloneVaultAudit(ctx context.Context, db *sql.DB, actorUserID uint64, eventType string, changes []model.AuditChange) error {
	var encoded any
	if len(changes) > 0 {
		raw, err := json.Marshal(changes)
		if err != nil {
			return fmt.Errorf("marshal vault audit changes: %w", err)
		}
		encoded = string(raw)
	}
	var actorArg any
	if actorUserID > 0 {
		actorArg = actorUserID
	}
	_, err := db.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, null, ?, 'succeeded', ?, utc_timestamp())
	`, actorArg, eventType, encoded)
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", eventType, err)
	}
	return nil
}
