package mysql

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const governanceWebhookVaultRewrappedEvent = "governance_webhook.vault_rewrapped"

// RewrapWebhooksWithAudit locks all governance_webhooks rows in one transaction,
// backfills legacy plaintext rows (url_ciphertext IS NULL), re-encrypts legacy
// key ciphertexts under primaryKeyID, re-redacts stored display URLs when
// drifted, and records one counts-only governance_webhook.vault_rewrapped audit
// event without ever exposing URLs or secrets.
func (r *WebhookRepository) RewrapWebhooksWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn service.WebhookRewrapFunc,
) (model.QueryCredentialSecretRewrapResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("begin governance webhook vault rewrap tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select id, url, coalesce(url_ciphertext, ''), signing_secret_ciphertext
		from governance_webhooks
		order by id asc
		for update
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("lock governance webhooks for rewrap: %w", err)
	}

	var list []service.WebhookRewrapRow
	for rows.Next() {
		var row service.WebhookRewrapRow
		if scanErr := rows.Scan(&row.ID, &row.URL, &row.URLCiphertext, &row.SigningSecretCiphertext); scanErr != nil {
			_ = rows.Close()
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("scan governance webhook for rewrap: %w", scanErr)
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("iterate governance webhooks for rewrap: %w", err)
	}
	if err := rows.Close(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("close governance webhooks cursor: %w", err)
	}

	res := model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID: primaryKeyID,
		TotalCount:   len(list),
	}
	for _, row := range list {
		newURL, newURLCT, newSigningCT, changed, fnErr := rewrapFn(row)
		if fnErr != nil {
			return model.QueryCredentialSecretRewrapResult{}, fnErr
		}
		if !changed {
			res.SkippedCount++
			continue
		}
		var urlCipherArg any
		if newURLCT != "" {
			urlCipherArg = newURLCT
		}
		if _, err := tx.ExecContext(ctx, `
			update governance_webhooks
			set url = ?, url_ciphertext = ?, signing_secret_ciphertext = ?
			where id = ?
		`, newURL, urlCipherArg, newSigningCT, row.ID); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped governance webhook %d: %w", row.ID, err)
		}
		res.RewrappedCount++
	}

	if actorUserID > 0 || res.RewrappedCount > 0 {
		changes := []model.AuditChange{
			{Field: "vault.primaryKeyId", Operation: model.AuditChangeUpdate, After: primaryKeyID},
			{Field: "webhook.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "webhook.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "webhook.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertCredentialSecretAuditTx(ctx, tx, actorUserID, governanceWebhookVaultRewrappedEvent, changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("commit governance webhook vault rewrap tx: %w", err)
	}
	return res, nil
}
