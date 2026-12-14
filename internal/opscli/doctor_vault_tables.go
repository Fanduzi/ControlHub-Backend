package opscli

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/repository/mysql"
)

// checkDoctorCredentialVault executes Check #4 (credential_vault), inspecting
// all 10 Vault-sealed secret tables for legacy-keyed envelopes while gracefully
// skipping tables absent on older schemas (ADR-6 / C-W1-P0-6).
func checkDoctorCredentialVault(ctx context.Context, getenv func(string) string, db *sql.DB) DoctorCheck {
	_, _, legacyKeys, err := config.ParseCredentialEncryptionConfig(
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID"),
		getenv("CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS"),
	)
	if err != nil {
		return DoctorCheck{
			Name:    "credential_vault",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}
	kr, err := ResolveVaultKeyring(getenv)
	if err != nil {
		return DoctorCheck{
			Name:    "credential_vault",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}
	defer kr.Close()

	primaryKeyID := kr.PrimaryKeyID()
	legacyKeyCount := len(legacyKeys)
	usingDerived := kr.IsDerivedFallback()
	isProduction := getenv("CONTROLHUB_ENVIRONMENT") != "nonproduction"

	details := map[string]any{
		"provider":              kr.ProviderName(),
		"activeEnvelopeVersion": kr.ActiveEnvelopeVersion(),
		"primaryKeyId":          primaryKeyID,
		"legacyKeyCount":        legacyKeyCount,
		"derivedFallback":       usingDerived,
	}

	var totalLegacy int64
	dbChecked := false
	if db != nil {
		qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
		defer cancel()
		tables, invErr := mysql.InspectVaultSecretInventory(qCtx, db, kr.ActiveEnvelopeVersion(), primaryKeyID, true)
		if invErr == nil {
			dbChecked = true
			tableSummary := make([]map[string]any, 0, len(tables))
			for _, tbl := range tables {
				totalLegacy += tbl.LegacyCount
				tableSummary = append(tableSummary, map[string]any{
					"table":        tbl.Table,
					"totalCount":   tbl.TotalCount,
					"primaryCount": tbl.PrimaryCount,
					"legacyCount":  tbl.LegacyCount,
				})
			}
			details["legacySealedSecretCount"] = totalLegacy
			details["tables"] = tableSummary
		}
	}

	var warnings []string
	if dbChecked && totalLegacy > 0 {
		warnings = append(warnings, fmt.Sprintf("%d secret(s) across vault tables sealed under legacy key(s); run controlhub vault rewrap", totalLegacy))
	}
	if usingDerived && isProduction {
		warnings = append(warnings, "using JWT_SECRET-derived vault key in production; configure CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY or external KMS")
	}
	if len(warnings) > 0 {
		return DoctorCheck{
			Name:    "credential_vault",
			Status:  DoctorWarn,
			Message: strings.Join(warnings, "; "),
			Details: details,
		}
	}
	return DoctorCheck{
		Name:    "credential_vault",
		Status:  DoctorOK,
		Message: fmt.Sprintf("vault keyring ready (provider=%s, primaryKeyId=%s, legacyKeyCount=%d)", kr.ProviderName(), primaryKeyID, legacyKeyCount),
		Details: details,
	}
}
