package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

// VaultSecretTableInventory inspects all 10 Vault-sealed secret tables in MySQL
// using server-side exact prefix matching without transferring ciphertext bytes.
// When ignoreMissingTables is true (e.g. controlhub doctor on older schemas),
// tables returning MySQL error 1146 are omitted gracefully.
func InspectVaultSecretInventory(
	ctx context.Context,
	db *sql.DB,
	envelopeVersion string,
	primaryKeyID string,
	ignoreMissingTables bool,
) ([]model.VaultTableSecretInventory, error) {
	if db == nil {
		return nil, errors.New("database handle is required")
	}
	prefix := envelopeVersion + "." + primaryKeyID + "."
	prefixLen := len(prefix)

	type tableQuery struct {
		table string
		query string
		args  []any
	}
	queries := []tableQuery{
		{
			table: "query_credential_secrets",
			query: `
				select count(*),
				       coalesce(sum(case when key_id = ? and left(dsn_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin then 1 else 0 end), 0)
				from query_credential_secrets
			`,
			args: []any{primaryKeyID, prefixLen, prefix},
		},
		{
			table: "governance_webhooks",
			query: `
				select count(*),
				       coalesce(sum(case when url_ciphertext is not null and url_ciphertext <> ''
				                         and left(url_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin
				                         and left(signing_secret_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin
				                         then 1 else 0 end), 0)
				from governance_webhooks
			`,
			args: []any{prefixLen, prefix, prefixLen, prefix},
		},
		{
			table: "user_mfa_totp",
			query: `
				select count(*),
				       coalesce(sum(case when left(secret_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin then 1 else 0 end), 0)
				from user_mfa_totp
			`,
			args: []any{prefixLen, prefix},
		},
		{
			table: "alert_integrations",
			query: `
				select count(*),
				       coalesce(sum(case when left(secret_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin then 1 else 0 end), 0)
				from alert_integrations
				where secret_ciphertext is not null and secret_ciphertext <> ''
			`,
			args: []any{prefixLen, prefix},
		},
		{
			table: "runbook_targets",
			query: `
				select count(*),
				       coalesce(sum(case when secret_key_id = ? and left(secret_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin then 1 else 0 end), 0)
				from runbook_targets
				where secret_ciphertext is not null and secret_ciphertext <> ''
			`,
			args: []any{primaryKeyID, prefixLen, prefix},
		},
		{
			table: "im_callback_configs",
			query: `
				select count(*),
				       coalesce(sum(case when signing_secret_key_id = ?
				                         and left(signing_secret_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin
				                         and (verification_token_ciphertext is null or verification_token_ciphertext = ''
				                              or (verification_token_key_id = ? and left(verification_token_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin))
				                         then 1 else 0 end), 0)
				from im_callback_configs
			`,
			args: []any{primaryKeyID, prefixLen, prefix, primaryKeyID, prefixLen, prefix},
		},
		{
			table: "ci_integrations",
			query: `
				select count(*),
				       coalesce(sum(case when secret_key_id = ? and left(secret_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin then 1 else 0 end), 0)
				from ci_integrations
			`,
			args: []any{primaryKeyID, prefixLen, prefix},
		},
		{
			table: "db_diagnostic_credentials",
			query: `
				select count(*),
				       coalesce(sum(case when key_id = ? and left(dsn_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin then 1 else 0 end), 0)
				from db_diagnostic_credentials
			`,
			args: []any{primaryKeyID, prefixLen, prefix},
		},
		{
			table: "db_execution_credentials",
			query: `
				select count(*),
				       coalesce(sum(case when key_id = ? and left(dsn_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin then 1 else 0 end), 0)
				from db_execution_credentials
			`,
			args: []any{primaryKeyID, prefixLen, prefix},
		},
		{
			table: "gitops_sql_integrations",
			query: `
				select count(*),
				       coalesce(sum(case when secret_key_id = ?
				                         and left(secret_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin
				                         and (status_token_ciphertext is null or status_token_ciphertext = ''
				                              or (status_token_key_id = ? and left(status_token_ciphertext, ?) collate utf8mb4_0900_bin = ? collate utf8mb4_0900_bin))
				                         then 1 else 0 end), 0)
				from gitops_sql_integrations
			`,
			args: []any{primaryKeyID, prefixLen, prefix, primaryKeyID, prefixLen, prefix},
		},
	}

	out := make([]model.VaultTableSecretInventory, 0, len(queries))
	for _, q := range queries {
		var total, primary int64
		err := db.QueryRowContext(ctx, q.query, q.args...).Scan(&total, &primary)
		if err != nil {
			if ignoreMissingTables && isMySQLTableNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("inspect vault table %s: %w", q.table, err)
		}
		legacy := total - primary
		if legacy < 0 {
			legacy = 0
		}
		out = append(out, model.VaultTableSecretInventory{
			Table:        q.table,
			TotalCount:   total,
			PrimaryCount: primary,
			LegacyCount:  legacy,
		})
	}
	return out, nil
}

func isMySQLTableNotFound(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1146
}
