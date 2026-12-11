package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
)

// GetCredential returns the credential metadata for one query CONNECTION —
// the composite row keyed by (resource_id, database_name). databaseName is the
// connection's database segment: ” addresses the legacy single-connection
// MySQL/TiDB row; a non-empty name addresses a PostgreSQL connection row.
// It distinguishes three outcomes so callers never mask a failure as "no row":
//   - no row -> sql.ErrNoRows;
//   - a row whose credential_ref OR environment_policy fails validation ->
//     model.ErrInvalidCredentialMetadata (fail closed so the resolver never
//     performs an env lookup with an unvalidated key). The scanned row is
//     returned ALONGSIDE the sentinel so status callers can report
//     configured=true; every caller checks the error before trusting the row;
//   - any other read error -> a wrapped error (propagated as a backend error).
//
// The environment_policy is returned as the typed enum.
func (r *QueryExecutionRepository) GetCredential(ctx context.Context, resourceID uint64, databaseName string) (model.QueryCredentialMetadata, error) {
	const q = `select id, resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy
	           from query_target_credentials where resource_id = ? and database_name = ?`
	var (
		meta      model.QueryCredentialMetadata
		enabled   bool
		policyStr string
	)
	err := r.db.QueryRowContext(ctx, q, resourceID, databaseName).Scan(
		&meta.ID, &meta.ResourceID, &meta.DatabaseName, &meta.DefaultSchema,
		&meta.Engine, &meta.CredentialRef, &enabled, &policyStr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.QueryCredentialMetadata{}, sql.ErrNoRows
		}
		return model.QueryCredentialMetadata{}, fmt.Errorf("get query credential: %w", err)
	}
	meta.Enabled = enabled
	meta.EnvironmentPolicy = model.QueryEnvironmentPolicy(policyStr)
	// Validate the stored metadata defense-in-depth: a row that bypassed the
	// write path (legacy/manual data) must fail closed. An invalid ref or policy
	// is a distinct condition from "no row" — surface the sentinel, not nil.
	if vErr := model.ValidateCredentialRef(meta.CredentialRef); vErr != nil {
		return meta, fmt.Errorf("credential_ref for resource %d is invalid: %w", resourceID, model.ErrInvalidCredentialMetadata)
	}
	if pErr := meta.EnvironmentPolicy.Validate(); pErr != nil {
		return meta, fmt.Errorf("environment_policy for resource %d is invalid: %w", resourceID, model.ErrInvalidCredentialMetadata)
	}
	return meta, nil
}

// ListCredentials returns every credential row for one resource, ordered by
// database_name (the composite connection key, ” first). It is the
// connections[] enumeration read for the query target list: rows are scanned
// and re-validated with the same fail-closed rules as GetCredential — a row
// with an invalid credential_ref or environment_policy fails the whole list
// (ErrInvalidCredentialMetadata), never degrades into a silently dropped
// connection. It never returns a DSN or password — only metadata.
func (r *QueryExecutionRepository) ListCredentials(ctx context.Context, resourceID uint64) ([]model.QueryCredentialMetadata, error) {
	const q = `select id, resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy
	           from query_target_credentials where resource_id = ? order by database_name`
	rows, err := r.db.QueryContext(ctx, q, resourceID)
	if err != nil {
		return nil, fmt.Errorf("list query credentials: %w", err)
	}
	defer rows.Close()

	var out []model.QueryCredentialMetadata
	for rows.Next() {
		var (
			meta      model.QueryCredentialMetadata
			enabled   bool
			policyStr string
		)
		if err := rows.Scan(
			&meta.ID, &meta.ResourceID, &meta.DatabaseName, &meta.DefaultSchema,
			&meta.Engine, &meta.CredentialRef, &enabled, &policyStr,
		); err != nil {
			return nil, fmt.Errorf("list query credentials scan: %w", err)
		}
		meta.Enabled = enabled
		meta.EnvironmentPolicy = model.QueryEnvironmentPolicy(policyStr)
		if vErr := model.ValidateCredentialRef(meta.CredentialRef); vErr != nil {
			return nil, fmt.Errorf("credential_ref for resource %d is invalid: %w", resourceID, model.ErrInvalidCredentialMetadata)
		}
		if pErr := meta.EnvironmentPolicy.Validate(); pErr != nil {
			return nil, fmt.Errorf("environment_policy for resource %d is invalid: %w", resourceID, model.ErrInvalidCredentialMetadata)
		}
		out = append(out, meta)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list query credentials rows: %w", err)
	}
	return out, nil
}

// ListCredentialsByResourceIDs loads credential rows for multiple resources in
// one batched query, ordered by (resource_id, database_name). Validation
// failures are captured per row via Invalid instead of aborting sibling
// resources so callers can preserve exact per-target classification semantics.
func (r *QueryExecutionRepository) ListCredentialsByResourceIDs(ctx context.Context, resourceIDs []uint64) (map[uint64][]model.QueryCredentialMetadata, map[uint64]bool, error) {
	if r.readModel != nil {
		return r.readModel.ListCredentialsByResourceIDs(ctx, resourceIDs)
	}
	out := make(map[uint64][]model.QueryCredentialMetadata, len(resourceIDs))
	invalid := make(map[uint64]bool)
	if len(resourceIDs) == 0 {
		return out, invalid, nil
	}
	seen := make(map[uint64]struct{}, len(resourceIDs))
	args := make([]any, 0, len(resourceIDs))
	for _, id := range resourceIDs {
		if id == 0 {
			continue
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			args = append(args, id)
		}
	}
	if len(args) == 0 {
		return out, invalid, nil
	}

	q := `select id, resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy
	      from query_target_credentials where resource_id in (` + buildInClause(len(args)) + `)
	      order by resource_id, database_name`
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("list query credentials batch: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			meta      model.QueryCredentialMetadata
			enabled   bool
			policyStr string
		)
		if err := rows.Scan(
			&meta.ID, &meta.ResourceID, &meta.DatabaseName, &meta.DefaultSchema,
			&meta.Engine, &meta.CredentialRef, &enabled, &policyStr,
		); err != nil {
			return nil, nil, fmt.Errorf("list query credentials batch scan: %w", err)
		}
		meta.Enabled = enabled
		meta.EnvironmentPolicy = model.QueryEnvironmentPolicy(policyStr)
		if model.ValidateCredentialRef(meta.CredentialRef) != nil || meta.EnvironmentPolicy.Validate() != nil {
			invalid[meta.ResourceID] = true
		}
		out[meta.ResourceID] = append(out[meta.ResourceID], meta)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("list query credentials batch rows: %w", err)
	}
	return out, invalid, nil
}

// UpsertCredentialMetadata writes or replaces a target's credential metadata. It
// is shared by the local/dev seed path (cmd/querydev) and the Phase 38A product
// write path, so it validates the credential_ref and environment_policy in-method
// (defense in depth — it never trusts the caller) and stores resource_id, engine,
// credential_ref, enabled, and environment_policy ONLY — never a DSN or password.
// The upsert keys on the existing unique (resource_id) index so repeated writes
// against the same target refresh its metadata instead of failing on the
// duplicate. Reads re-validate the ref fail-closed via model.ValidateCredentialRef.
func (r *QueryExecutionRepository) UpsertCredentialMetadata(ctx context.Context, meta model.QueryCredentialMetadata) error {
	if err := model.ValidateCredentialRef(meta.CredentialRef); err != nil {
		return fmt.Errorf("upsert query credential metadata: %w", err)
	}
	if err := meta.EnvironmentPolicy.Validate(); err != nil {
		return fmt.Errorf("upsert query credential metadata: %w", err)
	}
	if err := meta.ValidateConnectionIdentity(); err != nil {
		return fmt.Errorf("upsert query credential metadata: %w", err)
	}
	if _, err := r.db.ExecContext(ctx, upsertCredentialMetadataSQL,
		meta.ResourceID, meta.DatabaseName, meta.DefaultSchema, meta.Engine, meta.CredentialRef, meta.Enabled, string(meta.EnvironmentPolicy),
	); err != nil {
		return fmt.Errorf("upsert query credential metadata: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}

// UpsertCredentialMetadataWithAudit writes a target's credential metadata AND its
// audit event in a single transaction so the two can never diverge: if the audit
// insert fails, the metadata upsert is rolled back (no "configured but no audit"
// state). It validates the same way as UpsertCredentialMetadata (defense in
// depth) and stores metadata + audit only — never a DSN or password. The audit
// row records actor, target, event type, and result — never a DSN.
func (r *QueryExecutionRepository) UpsertCredentialMetadataWithAudit(ctx context.Context, meta model.QueryCredentialMetadata, actorUserID uint64, eventType, result string) error {
	if err := model.ValidateCredentialRef(meta.CredentialRef); err != nil {
		return fmt.Errorf("upsert query credential metadata: %w", err)
	}
	if err := meta.EnvironmentPolicy.Validate(); err != nil {
		return fmt.Errorf("upsert query credential metadata: %w", err)
	}
	if err := meta.ValidateConnectionIdentity(); err != nil {
		return fmt.Errorf("upsert query credential metadata: %w", err)
	}
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, upsertCredentialMetadataSQL,
			meta.ResourceID, meta.DatabaseName, meta.DefaultSchema, meta.Engine, meta.CredentialRef, meta.Enabled, string(meta.EnvironmentPolicy),
		); err != nil {
			return fmt.Errorf("upsert query credential metadata: %w", err)
		}
		if _, err := tx.ExecContext(ctx, insertAuditEventSQL, actorUserID, meta.ResourceID, eventType, result); err != nil {
			return fmt.Errorf("insert audit event: %w", err)
		}
		return nil
	})
	if err == nil {
		notifyReadModel(ctx, r.db, r.readModel)
	}
	return err
}

// DeleteCredentialMetadataWithAudit removes a target's credential metadata AND
// writes its audit event in a single transaction: if the audit insert fails, the
// delete is rolled back so the original metadata remains (no unattributed
// removal). The audit row records actor, target, event type, and result only.
func (r *QueryExecutionRepository) DeleteCredentialMetadataWithAudit(ctx context.Context, resourceID uint64, databaseName string, actorUserID uint64, eventType, result string) error {
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, deleteCredentialMetadataSQL, resourceID, databaseName); err != nil {
			return fmt.Errorf("delete query credential metadata: %w", err)
		}
		if _, err := tx.ExecContext(ctx, insertAuditEventSQL, actorUserID, resourceID, eventType, result); err != nil {
			return fmt.Errorf("insert audit event: %w", err)
		}
		return nil
	})
	if err == nil {
		notifyReadModel(ctx, r.db, r.readModel)
	}
	return err
}

// inTx runs fn inside a database transaction, rolling back on any error and
// committing only when fn returns nil. The deferred Rollback is a safe no-op
// after Commit. This is the atomic primitive for "metadata change + audit": the
// repository owns the transaction boundary so the service never stitches partial
// writes into a half-applied state.
func (r *QueryExecutionRepository) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin credential metadata transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit; safe on error
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit credential metadata transaction: %w", err)
	}
	return nil
}

// DeleteCredential removes one connection's credential metadata, addressed by
// the composite key (resource_id, database_name). It is idempotent: deleting a
// connection that has no row is not an error. It never touches a DSN (none is
// stored) and is the Phase 38A product delete path.
func (r *QueryExecutionRepository) DeleteCredential(ctx context.Context, resourceID uint64, databaseName string) error {
	if _, err := r.db.ExecContext(ctx, deleteCredentialMetadataSQL, resourceID, databaseName); err != nil {
		return fmt.Errorf("delete query credential metadata: %w", err)
	}
	notifyReadModel(ctx, r.db, r.readModel)
	return nil
}
