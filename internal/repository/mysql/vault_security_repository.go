package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
)

const kmsSelfTestAuditEvent = "security.kms.self_test"

// VaultSecurityRepository coordinates 10-table secret inventory inspection,
// lock-free CAS vault rewrap, and KMS self-test auditing in MySQL.
type VaultSecurityRepository struct {
	db *sql.DB
}

// NewVaultSecurityRepository constructs a MySQL-backed VaultSecurityRepository.
func NewVaultSecurityRepository(db *sql.DB) *VaultSecurityRepository {
	return &VaultSecurityRepository{db: db}
}

func (r *VaultSecurityRepository) InspectVaultInventory(
	ctx context.Context,
	envelopeVersion string,
	primaryKeyID string,
) ([]model.VaultTableSecretInventory, error) {
	return InspectVaultSecretInventory(ctx, r.db, envelopeVersion, primaryKeyID, false)
}

func (r *VaultSecurityRepository) RecordKMSSelfTestAudit(
	ctx context.Context,
	actorUserID uint64,
	status credvault.KMSHealthStatus,
) error {
	resultStr := "succeeded"
	if !status.Healthy {
		resultStr = "failed"
	}
	changes := []model.AuditChange{
		{Field: "kms.provider", Operation: model.AuditChangeUpdate, After: status.Provider},
		{Field: "kms.keyId", Operation: model.AuditChangeUpdate, After: status.KeyID},
		{Field: "kms.healthy", Operation: model.AuditChangeUpdate, After: status.Healthy},
		{Field: "kms.latencyMs", Operation: model.AuditChangeUpdate, After: status.LatencyMs},
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return fmt.Errorf("marshal kms self-test audit changes: %w", err)
	}
	var actorArg any
	if actorUserID > 0 {
		actorArg = actorUserID
	}
	_, err = r.db.ExecContext(ctx, `
		insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result, changes, created_at)
		values (?, null, null, ?, ?, ?, utc_timestamp())
	`, actorArg, kmsSelfTestAuditEvent, resultStr, string(raw))
	if err != nil {
		return fmt.Errorf("insert %s audit event: %w", kmsSelfTestAuditEvent, err)
	}
	return nil
}

// RewrapAllVaultTables executes lock-free CAS rewrap across ALL 10 Vault-sealed
// secret tables (query_credential_secrets, governance_webhooks, user_mfa_totp,
// alert_integrations, runbook_targets, im_callback_configs, ci_integrations,
// db_diagnostic_credentials, db_execution_credentials, gitops_sql_integrations).
func (r *VaultSecurityRepository) RewrapAllVaultTables(
	ctx context.Context,
	keyring *credvault.Keyring,
	legacyJWTSecret string,
	actorUserID uint64,
) (model.UnifiedVaultRewrapResult, error) {
	if keyring == nil {
		return model.UnifiedVaultRewrapResult{}, errors.New("vault keyring is required")
	}
	primaryKeyID := keyring.PrimaryKeyID()
	agg := model.UnifiedVaultRewrapResult{
		Provider:              keyring.ProviderName(),
		ActiveEnvelopeVersion: keyring.ActiveEnvelopeVersion(),
		PrimaryKeyID:          primaryKeyID,
		Tables:                make([]model.VaultTableRewrapResult, 0, 10),
	}
	appendTable := func(name string, sub model.QueryCredentialSecretRewrapResult) {
		agg.TotalCount += sub.TotalCount
		agg.RewrappedCount += sub.RewrappedCount
		agg.SkippedCount += sub.SkippedCount
		agg.Tables = append(agg.Tables, model.VaultTableRewrapResult{
			Table:          name,
			TotalCount:     sub.TotalCount,
			RewrappedCount: sub.RewrappedCount,
			SkippedCount:   sub.SkippedCount,
		})
	}

	// 1. query_credential_secrets
	credRepo := NewQueryCredentialSecretRepository(r.db)
	credRes, err := credRepo.RewrapSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(rec model.QueryCredentialSecretRecord) (string, string, bool, error) {
		newCT, rewrapped, rErr := keyring.RewrapContext(ctx, rec.CredentialRef, rec.DSNCiphertext)
		if rErr != nil {
			return "", "", false, fmt.Errorf("rewrap managed credential secret %q: failed to decrypt or re-encrypt", rec.CredentialRef)
		}
		if !rewrapped && rec.KeyID == primaryKeyID {
			return primaryKeyID, rec.DSNCiphertext, false, nil
		}
		return primaryKeyID, newCT, true, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("query_credential_secrets", credRes)

	// 2. governance_webhooks (including pre-00052 plaintext URL backfill & wh1/cv1/ev1 rewrap)
	webhookCipher, err := webhook.NewKeyringSecretCipher(keyring, legacyJWTSecret)
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, fmt.Errorf("initialize webhook vault cipher: %w", err)
	}
	webhookRepo := NewWebhookRepository(r.db)
	webhookRes, err := webhookRepo.RewrapWebhooksWithAudit(ctx, primaryKeyID, actorUserID, func(row service.WebhookRewrapRow) (string, string, string, bool, error) {
		newURL, newURLCT, newSigCT, changed, rwErr := webhookCipher.RewrapRowContext(ctx, row.ID, row.URL, row.URLCiphertext, row.SigningSecretCiphertext)
		if rwErr != nil {
			return "", "", "", false, fmt.Errorf("rewrap governance webhook %d: %w", row.ID, rwErr)
		}
		return newURL, newURLCT, newSigCT, changed, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("governance_webhooks", webhookRes)

	// 3. user_mfa_totp (CRITICAL: prevents MFA login lockout across key/KMS rotations)
	mfaRepo := NewUserMFARepository(r.db)
	mfaRes, err := mfaRepo.RewrapUserMFASecretsWithAudit(ctx, primaryKeyID, actorUserID, func(row UserMFARewrapRow) (string, bool, error) {
		newCT, rewrapped, rErr := keyring.RewrapContext(ctx, service.MFATOTPAAD(row.UserID), row.SecretCiphertext)
		if rErr != nil {
			return "", false, fmt.Errorf("rewrap user_mfa_totp %d: failed to decrypt or re-encrypt", row.UserID)
		}
		if !rewrapped {
			return row.SecretCiphertext, false, nil
		}
		return newCT, true, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("user_mfa_totp", mfaRes)

	// 4. alert_integrations (CRITICAL: preserves HMAC alert intake across rotations)
	alertRepo := NewAlertIntegrationRepository(r.db)
	alertRes, err := alertRepo.RewrapAlertIntegrationSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(row AlertIntegrationRewrapRow) (string, bool, error) {
		newCT, rewrapped, rErr := keyring.RewrapContext(ctx, service.AlertIntegrationSecretAAD(row.IntegrationKey), row.SecretCiphertext)
		if rErr != nil {
			return "", false, fmt.Errorf("rewrap alert_integrations %d: failed to decrypt or re-encrypt", row.ID)
		}
		if !rewrapped {
			return row.SecretCiphertext, false, nil
		}
		return newCT, true, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("alert_integrations", alertRes)

	// 5. runbook_targets
	targetRepo := NewRunbookTargetRepository(r.db)
	targetRes, err := targetRepo.RewrapRunbookTargetSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(secretRef, keyID, ciphertext string) (string, string, bool, error) {
		aad := "runbook-target-auth:" + secretRef
		newCT, rewrapped, rErr := keyring.RewrapContext(ctx, aad, ciphertext)
		if rErr != nil {
			return "", "", false, fmt.Errorf("rewrap runbook target secret %q: failed to decrypt or re-encrypt", secretRef)
		}
		if !rewrapped && keyID == primaryKeyID {
			return primaryKeyID, ciphertext, false, nil
		}
		return primaryKeyID, newCT, true, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("runbook_targets", targetRes)

	// 6. im_callback_configs
	imRepo := NewIMCallbackRepository(r.db)
	imRes, err := imRepo.RewrapIMCallbackSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(row service.IMCallbackRewrapRow) (string, string, string, string, bool, error) {
		return rewrapIMCallbackRowContext(ctx, keyring, row)
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("im_callback_configs", imRes)

	// 7. ci_integrations
	ciRepo := NewCIIntegrationRepository(r.db)
	ciRes, err := ciRepo.RewrapCIIntegrationSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(row service.CIIntegrationRewrapRow) (string, string, bool, error) {
		newCT, rewrapped, rErr := keyring.RewrapContext(ctx, service.CIIntegrationSecretAAD(row.IntegrationKey), row.SecretCiphertext)
		if rErr != nil {
			return "", "", false, fmt.Errorf("rewrap ci_integrations %d secret: failed to decrypt or re-encrypt", row.ID)
		}
		if !rewrapped && row.SecretKeyID == primaryKeyID {
			return row.SecretCiphertext, primaryKeyID, false, nil
		}
		return newCT, primaryKeyID, true, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("ci_integrations", ciRes)

	// 8. db_diagnostic_credentials
	dbDiagRepo := NewDBDiagnosticsRepository(r.db)
	dbDiagRes, err := dbDiagRepo.RewrapCredentialSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(row service.DBDiagCredentialRewrapRow) (string, string, bool, error) {
		newCT, rewrapped, rErr := keyring.RewrapContext(ctx, service.DBDiagCredentialAAD(row.CredentialKind, row.SecretRef), row.DSNCiphertext)
		if rErr != nil {
			return "", "", false, fmt.Errorf("rewrap db_diagnostic_credentials %d secret: failed to decrypt or re-encrypt", row.ID)
		}
		if !rewrapped && row.KeyID == primaryKeyID {
			return row.DSNCiphertext, primaryKeyID, false, nil
		}
		return newCT, primaryKeyID, true, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("db_diagnostic_credentials", dbDiagRes)

	// 9. db_execution_credentials (preserves policy_version across pure key rewrap)
	dbExecRepo := NewDBExecCredentialRepository(r.db)
	dbExecRes, err := dbExecRepo.RewrapCredentialSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(row service.DBExecCredentialRewrapRow) (string, string, bool, error) {
		newCT, rewrapped, rErr := keyring.RewrapContext(ctx, service.DBExecCredentialAAD(row.SecretRef), row.DSNCiphertext)
		if rErr != nil {
			return "", "", false, fmt.Errorf("rewrap db_execution_credentials %d secret: failed to decrypt or re-encrypt", row.ID)
		}
		if !rewrapped && row.KeyID == primaryKeyID {
			return row.DSNCiphertext, primaryKeyID, false, nil
		}
		return newCT, primaryKeyID, true, nil
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("db_execution_credentials", dbExecRes)

	// 10. gitops_sql_integrations (secret_ciphertext + optional status_token_ciphertext)
	gitOpsRepo := NewGitOpsSQLRepository(r.db)
	gitOpsRes, err := gitOpsRepo.RewrapGitOpsSQLSecretsWithAudit(ctx, primaryKeyID, actorUserID, func(row service.GitOpsSQLRewrapRow) (string, string, string, string, bool, error) {
		return service.RewrapGitOpsSQLRowContext(ctx, keyring, row)
	})
	if err != nil {
		return model.UnifiedVaultRewrapResult{}, err
	}
	appendTable("gitops_sql_integrations", gitOpsRes)

	return agg, nil
}

func rewrapIMCallbackRowContext(
	ctx context.Context,
	keyring *credvault.Keyring,
	row service.IMCallbackRewrapRow,
) (sigCT, sigKeyID, verCT, verKeyID string, changed bool, err error) {
	primaryKeyID := keyring.PrimaryKeyID()
	sigCT, sigKeyID = row.SigningSecretCiphertext, row.SigningSecretKeyID
	verCT, verKeyID = row.VerificationTokenCiphertext, row.VerificationTokenKeyID

	newSig, sigRewrapped, rErr := keyring.RewrapContext(ctx, service.IMCallbackSigningSecretAAD(row.CallbackKey), row.SigningSecretCiphertext)
	if rErr != nil {
		return "", "", "", "", false, fmt.Errorf("rewrap im_callback_configs %d signing secret: failed to decrypt or re-encrypt", row.ID)
	}
	if sigRewrapped || row.SigningSecretKeyID != primaryKeyID {
		sigCT = newSig
		sigKeyID = primaryKeyID
		changed = true
	}
	if row.VerificationTokenCiphertext != "" {
		newVer, verRewrapped, vErr := keyring.RewrapContext(ctx, service.IMCallbackVerificationTokenAAD(row.CallbackKey), row.VerificationTokenCiphertext)
		if vErr != nil {
			return "", "", "", "", false, fmt.Errorf("rewrap im_callback_configs %d verification token: failed to decrypt or re-encrypt", row.ID)
		}
		if verRewrapped || row.VerificationTokenKeyID != primaryKeyID {
			verCT = newVer
			verKeyID = primaryKeyID
			changed = true
		}
	}
	return sigCT, sigKeyID, verCT, verKeyID, changed, nil
}

var _ service.VaultSecurityStore = (*VaultSecurityRepository)(nil)
