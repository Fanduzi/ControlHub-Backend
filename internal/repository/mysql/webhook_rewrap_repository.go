package mysql

import (
	"context"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const governanceWebhookVaultRewrappedEvent = "governance_webhook.vault_rewrapped"

// RewrapWebhooksWithAudit reads governance_webhooks rows without holding InnoDB
// row locks across external KMS RPCs, backfills legacy plaintext rows
// (url_ciphertext IS NULL), re-encrypts legacy key ciphertexts under
// primaryKeyID, re-redacts stored display URLs when drifted, commits each
// updated row via optimistic CAS, and records one counts-only
// governance_webhook.vault_rewrapped audit event.
func (r *WebhookRepository) RewrapWebhooksWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn service.WebhookRewrapFunc,
) (model.QueryCredentialSecretRewrapResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		select id, url, coalesce(url_ciphertext, ''), signing_secret_ciphertext
		from governance_webhooks
		order by id asc
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("list governance webhooks for rewrap: %w", err)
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
		execRes, err := r.db.ExecContext(ctx, `
			update governance_webhooks
			set url = ?, url_ciphertext = ?, signing_secret_ciphertext = ?
			where id = ?
			  and url = ?
			  and coalesce(url_ciphertext, '') = ?
			  and signing_secret_ciphertext = ?
		`, newURL, urlCipherArg, newSigningCT, row.ID, row.URL, row.URLCiphertext, row.SigningSecretCiphertext)
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped governance webhook %d: %w", row.ID, err)
		}
		affected, err := execRes.RowsAffected()
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("read rewrapped governance webhook %d rows affected: %w", row.ID, err)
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
			{Field: "webhook.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "webhook.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "webhook.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertStandaloneVaultAudit(ctx, r.db, actorUserID, governanceWebhookVaultRewrappedEvent, changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	return res, nil
}
