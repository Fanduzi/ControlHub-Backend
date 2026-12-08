package readmodel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func (s *Store) readEpoch(ctx context.Context) (uint64, error) {
	var epoch uint64
	err := s.db.QueryRowContext(ctx, `SELECT epoch FROM control_plane_epoch WHERE id = 1`).Scan(&epoch)
	if err != nil {
		// Pre-migration or partial-schema test DBs without control_plane_epoch
		// return 0 without failing snapshot loads.
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, nil
	}
	return epoch, nil
}

func (s *Store) loadFromDB(ctx context.Context) (*Snapshot, error) {
	epoch, _ := s.readEpoch(ctx)

	users, err := s.loadUsers(ctx)
	if err != nil {
		return nil, err
	}
	machineCreds, machineLastUsed, err := s.loadMachineCredentials(ctx)
	if err != nil {
		return nil, err
	}
	envs, err := s.loadEnvironments(ctx)
	if err != nil {
		return nil, err
	}
	owners, err := s.loadOwners(ctx)
	if err != nil {
		return nil, err
	}
	roles, err := s.loadRoles(ctx)
	if err != nil {
		return nil, err
	}
	discByTarget, discByScope, err := s.loadDisclosurePolicies(ctx)
	if err != nil {
		return nil, err
	}
	credsByRes, invalidCreds, err := s.loadQueryCredentials(ctx)
	if err != nil {
		return nil, err
	}
	searchDocs, err := s.loadSearchDocs(ctx)
	if err != nil {
		return nil, err
	}

	return &Snapshot{
		Epoch:                      epoch,
		LoadedAt:                   s.clock(),
		UsersByID:                  users,
		MachineCredsByLookupID:     machineCreds,
		MachineCredLastUsed:        machineLastUsed,
		Environments:               envs,
		Owners:                     owners,
		Roles:                      roles,
		DisclosureByTarget:         discByTarget,
		DisclosureByScope:          discByScope,
		CredentialsByResource:      credsByRes,
		InvalidCredentialResources: invalidCreds,
		SearchDocs:                 searchDocs,
	}, nil
}

func (s *Store) loadUsers(ctx context.Context) (map[uint64]model.UserCredential, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT users.id, users.email, roles.name, users.is_active, users.authorization_version
		FROM users
		JOIN roles ON roles.id = users.role_id`)
	if err != nil {
		return nil, fmt.Errorf("readmodel load users: %w", err)
	}
	defer rows.Close()

	out := make(map[uint64]model.UserCredential)
	for rows.Next() {
		var u model.UserCredential
		var active int
		if err := rows.Scan(&u.ID, &u.Email, &u.RoleName, &active, &u.AuthorizationVersion); err != nil {
			return nil, fmt.Errorf("readmodel scan user: %w", err)
		}
		u.IsActive = active != 0
		out[u.ID] = u
	}
	return out, rows.Err()
}

func (s *Store) loadMachineCredentials(ctx context.Context) (map[string]MachineCredentialRecord, map[uint64]*time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.name, p.created_by_user_id, p.created_at,
		       p.owner_user_id, p.owner_authorization_version,
		       c.id, c.machine_principal_id, c.lookup_id, c.scopes, c.expires_at,
		       c.last_used_at, c.revoked_at, c.rotated_from_credential_id, c.created_at, c.secret_hash
		FROM machine_principal_credentials c
		JOIN machine_principals p ON p.id = c.machine_principal_id`)
	if err != nil {
		return nil, nil, fmt.Errorf("readmodel load machine credentials: %w", err)
	}
	defer rows.Close()

	out := make(map[string]MachineCredentialRecord)
	lastUsed := make(map[uint64]*time.Time)
	for rows.Next() {
		var rec MachineCredentialRecord
		var scopesRaw, hash []byte
		var ownerID, ownerVersion sql.Null[uint64]
		if err := rows.Scan(
			&rec.Principal.ID, &rec.Principal.Name, &rec.Principal.CreatedByUserID, &rec.Principal.CreatedAt,
			&ownerID, &ownerVersion,
			&rec.Credential.ID, &rec.Credential.MachinePrincipalID, &rec.Credential.LookupID, &scopesRaw, &rec.Credential.ExpiresAt,
			&rec.Credential.LastUsedAt, &rec.Credential.RevokedAt, &rec.Credential.RotatedFromCredentialID, &rec.Credential.CreatedAt, &hash,
		); err != nil {
			return nil, nil, fmt.Errorf("readmodel scan machine credential: %w", err)
		}
		if ownerID.Valid {
			v := ownerID.V
			rec.Principal.OwnerUserID = &v
			if ownerVersion.Valid {
				ver := ownerVersion.V
				rec.Principal.OwnerAuthorizationVersion = &ver
			}
		}
		if len(hash) != sha256.Size {
			// Skip corrupt row so live DB lookup surfaces the exact error.
			continue
		}
		copy(rec.SecretHash[:], hash)
		if err := json.Unmarshal(scopesRaw, &rec.Credential.Scopes); err != nil {
			continue
		}
		normScopes, err := model.NormalizeMachineScopes(rec.Credential.Scopes)
		if err != nil {
			continue
		}
		rec.Credential.Scopes = normScopes
		out[rec.Credential.LookupID] = rec
		if rec.Credential.LastUsedAt != nil {
			t := *rec.Credential.LastUsedAt
			lastUsed[rec.Credential.ID] = &t
		}
	}
	return out, lastUsed, rows.Err()
}

func (s *Store) loadEnvironments(ctx context.Context) ([]model.Environment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, slug, description, created_at FROM environments ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("readmodel load environments: %w", err)
	}
	defer rows.Close()
	out := make([]model.Environment, 0)
	for rows.Next() {
		var item model.Environment
		if err := rows.Scan(&item.ID, &item.Name, &item.Slug, &item.Description, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("readmodel scan environment: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) loadOwners(ctx context.Context) ([]model.Owner, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, email, created_at FROM owners ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("readmodel load owners: %w", err)
	}
	defer rows.Close()
	out := make([]model.Owner, 0)
	for rows.Next() {
		var item model.Owner
		if err := rows.Scan(&item.ID, &item.Name, &item.Email, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("readmodel scan owner: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) loadRoles(ctx context.Context) ([]model.Role, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, description, created_at FROM roles ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("readmodel load roles: %w", err)
	}
	defer rows.Close()
	out := make([]model.Role, 0)
	for rows.Next() {
		var item model.Role
		if err := rows.Scan(&item.ID, &item.Name, &item.Description, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("readmodel scan role: %w", err)
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) loadDisclosurePolicies(ctx context.Context) (
	map[uint64][]model.ResultDisclosurePolicy,
	map[DisclosureScopeKey]model.ResultDisclosurePolicy,
	error,
) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, target_resource_id, database_name, schema_name, object_name, column_name, mode, created_at, updated_at
		FROM query_result_disclosure_policies
		ORDER BY target_resource_id, database_name, schema_name, object_name, column_name`)
	if err != nil {
		return nil, nil, fmt.Errorf("readmodel load disclosure policies: %w", err)
	}
	defer rows.Close()

	byTarget := make(map[uint64][]model.ResultDisclosurePolicy)
	byScope := make(map[DisclosureScopeKey]model.ResultDisclosurePolicy)
	for rows.Next() {
		var p model.ResultDisclosurePolicy
		var mode string
		if err := rows.Scan(
			&p.ID, &p.TargetResourceID, &p.DatabaseName, &p.SchemaName, &p.ObjectName, &p.ColumnName,
			&mode, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, nil, fmt.Errorf("readmodel scan disclosure policy: %w", err)
		}
		p.Mode = model.ResultDisclosureMode(mode)
		byTarget[p.TargetResourceID] = append(byTarget[p.TargetResourceID], p)
		byScope[DisclosureScopeKey{
			TargetResourceID: p.TargetResourceID,
			DatabaseName:     p.DatabaseName,
			SchemaName:       p.SchemaName,
			ObjectName:       p.ObjectName,
			ColumnName:       p.ColumnName,
		}] = p
	}
	return byTarget, byScope, rows.Err()
}

func (s *Store) loadQueryCredentials(ctx context.Context) (
	map[uint64][]model.QueryCredentialMetadata,
	map[uint64]bool,
	error,
) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy
		FROM query_target_credentials
		ORDER BY resource_id, database_name`)
	if err != nil {
		return nil, nil, fmt.Errorf("readmodel load query credentials: %w", err)
	}
	defer rows.Close()

	byRes := make(map[uint64][]model.QueryCredentialMetadata)
	invalid := make(map[uint64]bool)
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
			return nil, nil, fmt.Errorf("readmodel scan query credential: %w", err)
		}
		meta.Enabled = enabled
		meta.EnvironmentPolicy = model.QueryEnvironmentPolicy(policyStr)
		if model.ValidateCredentialRef(meta.CredentialRef) != nil || meta.EnvironmentPolicy.Validate() != nil {
			invalid[meta.ResourceID] = true
		}
		byRes[meta.ResourceID] = append(byRes[meta.ResourceID], meta)
	}
	return byRes, invalid, rows.Err()
}

func (s *Store) loadSearchDocs(ctx context.Context) ([]ResourceSearchDoc, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, display_name FROM resources ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("readmodel load resource search base: %w", err)
	}
	docs := make([]ResourceSearchDoc, 0)
	indexByID := make(map[uint64]int)
	for rows.Next() {
		var id uint64
		var name, displayName string
		if err := rows.Scan(&id, &name, &displayName); err != nil {
			rows.Close()
			return nil, fmt.Errorf("readmodel scan resource search base: %w", err)
		}
		terms := make([]string, 0, 4)
		if name != "" {
			terms = append(terms, strings.ToLower(name))
		}
		if displayName != "" && !strings.EqualFold(displayName, name) {
			terms = append(terms, strings.ToLower(displayName))
		}
		indexByID[id] = len(docs)
		docs = append(docs, ResourceSearchDoc{ID: id, TermsLower: terms})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(docs) == 0 {
		return docs, nil
	}

	// Single UNION ALL pass across the 9 secondary search tables used by
	// ResourceRepository.ListResources (aliases, external identifiers, and
	// typed-profile endpoints/hosts/IPs).
	extraRows, err := s.db.QueryContext(ctx, `
		SELECT resource_id, alias FROM resource_aliases
		UNION ALL
		SELECT resource_id, external_value FROM resource_external_identifiers
		UNION ALL
		SELECT resource_id, hostname FROM resource_profiles_host
		UNION ALL
		SELECT resource_id, ip_address FROM resource_profiles_host
		UNION ALL
		SELECT resource_id, host FROM resource_profiles_database_instance
		UNION ALL
		SELECT resource_id, primary_endpoint FROM resource_profiles_database_cluster
		UNION ALL
		SELECT resource_id, fqdn FROM resource_profiles_domain_name
		UNION ALL
		SELECT resource_id, ip_address FROM resource_profiles_virtual_ip
		UNION ALL
		SELECT resource_id, host FROM resource_profiles_database_proxy
		UNION ALL
		SELECT resource_id, endpoint FROM resource_profiles_control_plane_component`)
	if err != nil {
		return nil, fmt.Errorf("readmodel load resource search terms: %w", err)
	}
	defer extraRows.Close()

	for extraRows.Next() {
		var id uint64
		var term sql.NullString
		if err := extraRows.Scan(&id, &term); err != nil {
			return nil, fmt.Errorf("readmodel scan resource search term: %w", err)
		}
		if !term.Valid || term.String == "" {
			continue
		}
		if idx, ok := indexByID[id]; ok {
			docs[idx].TermsLower = append(docs[idx].TermsLower, strings.ToLower(term.String))
		}
	}
	return docs, extraRows.Err()
}
