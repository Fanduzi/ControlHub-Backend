package mysql

import (
	"context"
	"fmt"

	"github.com/fan/controlhub/internal/model"
)

const userMFAVaultRewrappedEvent = "user.mfa.vault_rewrapped"

// UserMFARewrapRow holds the non-sensitive lookup key and encrypted TOTP seed
// for one user_mfa_totp row during lock-free CAS vault rewrap.
type UserMFARewrapRow struct {
	UserID           uint64
	SecretCiphertext string
}

// RewrapUserMFASecretsWithAudit re-encrypts legacy-keyed user_mfa_totp rows
// onto primaryKeyID without holding InnoDB row locks across KMS crypto RPCs.
// Each changed row commits via optimistic CAS (WHERE user_id = ? AND secret_ciphertext = ?)
// and records one counts-only user.mfa.vault_rewrapped audit event.
func (r *UserMFARepository) RewrapUserMFASecretsWithAudit(
	ctx context.Context,
	primaryKeyID string,
	actorUserID uint64,
	rewrapFn func(row UserMFARewrapRow) (newCiphertext string, changed bool, err error),
) (model.QueryCredentialSecretRewrapResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		select user_id, secret_ciphertext
		from user_mfa_totp
		order by user_id asc
	`)
	if err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("list user mfa totp secrets for rewrap: %w", err)
	}
	var list []UserMFARewrapRow
	for rows.Next() {
		var row UserMFARewrapRow
		if scanErr := rows.Scan(&row.UserID, &row.SecretCiphertext); scanErr != nil {
			_ = rows.Close()
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("scan user mfa totp secret for rewrap: %w", scanErr)
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("iterate user mfa totp secrets for rewrap: %w", err)
	}
	if err := rows.Close(); err != nil {
		return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("close user mfa totp cursor: %w", err)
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
		execRes, err := r.db.ExecContext(ctx, `
			update user_mfa_totp
			set secret_ciphertext = ?
			where user_id = ? and secret_ciphertext = ?
		`, newCT, row.UserID, row.SecretCiphertext)
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("update rewrapped user mfa totp %d: %w", row.UserID, err)
		}
		affected, err := execRes.RowsAffected()
		if err != nil {
			return model.QueryCredentialSecretRewrapResult{}, fmt.Errorf("read rewrapped user mfa totp %d rows affected: %w", row.UserID, err)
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
			{Field: "userMfa.totalCount", Operation: model.AuditChangeUpdate, After: res.TotalCount},
			{Field: "userMfa.rewrappedCount", Operation: model.AuditChangeUpdate, After: res.RewrappedCount},
			{Field: "userMfa.skippedCount", Operation: model.AuditChangeUpdate, After: res.SkippedCount},
		}
		if err := insertStandaloneVaultAudit(ctx, r.db, actorUserID, userMFAVaultRewrappedEvent, changes); err != nil {
			return model.QueryCredentialSecretRewrapResult{}, err
		}
	}
	return res, nil
}
