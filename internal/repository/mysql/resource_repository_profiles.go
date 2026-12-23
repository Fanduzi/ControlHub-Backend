package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func (r *ResourceRepository) GetResourceProfile(id uint64) (*model.ResourceProfileResponse, error) {
	return r.GetResourceProfileContext(context.Background(), id)
}

func (r *ResourceRepository) GetResourceProfileContext(ctx context.Context, id uint64) (*model.ResourceProfileResponse, error) {
	res, err := r.GetResourceContext(ctx, id)
	if err != nil {
		return nil, err
	}

	profile, err := fetchProfile(ctx, r.db, res.ID, res.ResourceType)
	if err != nil {
		return nil, err
	}

	return &model.ResourceProfileResponse{
		ResourceID:      res.ID,
		ResourceType:    res.ResourceType,
		ResourceSubtype: res.ResourceSubtype,
		Profile:         profile,
	}, nil
}

// GetResourceProfiles loads typed profiles for a slice of resource IDs in
// bounded placeholder batches so large fleet queries never hit MySQL error 1390.
func (r *ResourceRepository) GetResourceProfiles(ctx context.Context, ids []uint64) (map[uint64]map[string]any, error) {
	profiles := make(map[uint64]map[string]any, len(ids))
	if len(ids) == 0 {
		return profiles, nil
	}

	for start := 0; start < len(ids); start += resourceIDLookupBatchSize {
		end := min(start+resourceIDLookupBatchSize, len(ids))
		chunk := ids[start:end]
		args := uint64Args(chunk)
		rows, err := r.db.QueryContext(ctx, `select r.id, case r.resource_type
			when 'database_instance' then case when dpi.resource_id is null then null else json_object('engine', dpi.engine, 'version', dpi.version, 'host', dpi.host, 'port', dpi.port, 'role', dpi.role) end
			when 'database_cluster' then case when dpc.resource_id is null then null else json_object('engine', dpc.engine, 'topologyMode', dpc.topology_mode, 'primaryEndpoint', dpc.primary_endpoint) end
			when 'service' then case when sp.resource_id is null then null else json_object('systemName', sp.system_name, 'repositoryUrl', sp.repository_url, 'runtimeEnv', sp.runtime_env) end
			when 'host' then case when hp.resource_id is null then null else json_object('hostname', hp.hostname, 'ipAddress', hp.ip_address, 'osName', hp.os_name) end
			when 'domain_name' then case when dnp.resource_id is null then null else json_object('fqdn', dnp.fqdn) end
			when 'database_proxy' then case when dpp.resource_id is null then null else json_object('technologySubtype', dpp.technology_subtype, 'host', dpp.host, 'port', dpp.port, 'role', dpp.role, 'version', dpp.version) end
			when 'virtual_ip' then case when vip.resource_id is null then null else json_object('ipAddress', vip.ip_address) end
			when 'control_plane_component' then case when cpp.resource_id is null then null else json_object('componentSubtype', cpp.component_subtype, 'endpoint', cpp.endpoint, 'version', cpp.version, 'role', cpp.role) end
			else json_object() end
			from resources r
			left join resource_profiles_database_instance dpi on dpi.resource_id = r.id
			left join resource_profiles_database_cluster dpc on dpc.resource_id = r.id
			left join resource_profiles_service sp on sp.resource_id = r.id
			left join resource_profiles_host hp on hp.resource_id = r.id
			left join resource_profiles_domain_name dnp on dnp.resource_id = r.id
			left join resource_profiles_database_proxy dpp on dpp.resource_id = r.id
			left join resource_profiles_virtual_ip vip on vip.resource_id = r.id
			left join resource_profiles_control_plane_component cpp on cpp.resource_id = r.id
			where r.id in (`+buildInClause(len(chunk))+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("list resource profiles: %w", err)
		}
		for rows.Next() {
			var id uint64
			var rawProfile sql.NullString
			if err := rows.Scan(&id, &rawProfile); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan resource profile: %w", err)
			}
			profile := map[string]any{}
			if rawProfile.Valid && rawProfile.String != "" {
				if err := json.Unmarshal([]byte(rawProfile.String), &profile); err != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("decode resource profile: %w", err)
				}
			}
			profiles[id] = profile
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("list resource profiles: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close resource profiles: %w", err)
		}
	}
	return profiles, nil
}

func (r *ResourceRepository) fetchProfile(resourceID uint64, resourceType model.ResourceType) (map[string]any, error) {
	return fetchProfile(context.Background(), r.db, resourceID, resourceType)
}

type profileQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func fetchProfile(ctx context.Context, q profileQueryer, id uint64, resourceType model.ResourceType) (map[string]any, error) {
	var err error
	switch resourceType {
	case model.ResourceTypeDatabaseInstance:
		var engine, version, host, role string
		var port int
		err = q.QueryRowContext(ctx, `select engine, version, host, port, role from resource_profiles_database_instance where resource_id = ?`, id).Scan(&engine, &version, &host, &port, &role)
		if err == nil {
			return map[string]any{"engine": engine, "version": version, "host": host, "port": port, "role": role}, nil
		}
	case model.ResourceTypeDatabaseCluster:
		var engine, topologyMode, primaryEndpoint string
		err = q.QueryRowContext(ctx, `select engine, topology_mode, primary_endpoint from resource_profiles_database_cluster where resource_id = ?`, id).Scan(&engine, &topologyMode, &primaryEndpoint)
		if err == nil {
			return map[string]any{"engine": engine, "topologyMode": topologyMode, "primaryEndpoint": primaryEndpoint}, nil
		}
	case model.ResourceTypeService:
		var systemName, repositoryURL, runtimeEnv string
		err = q.QueryRowContext(ctx, `select system_name, repository_url, runtime_env from resource_profiles_service where resource_id = ?`, id).Scan(&systemName, &repositoryURL, &runtimeEnv)
		if err == nil {
			return map[string]any{"systemName": systemName, "repositoryUrl": repositoryURL, "runtimeEnv": runtimeEnv}, nil
		}
	case model.ResourceTypeHost:
		var hostname, ipAddress, osName string
		err = q.QueryRowContext(ctx, `select hostname, ip_address, os_name from resource_profiles_host where resource_id = ?`, id).Scan(&hostname, &ipAddress, &osName)
		if err == nil {
			return map[string]any{"hostname": hostname, "ipAddress": ipAddress, "osName": osName}, nil
		}
	case model.ResourceTypeDomainName:
		var fqdn string
		err = q.QueryRowContext(ctx, `select fqdn from resource_profiles_domain_name where resource_id = ?`, id).Scan(&fqdn)
		if err == nil {
			return map[string]any{"fqdn": fqdn}, nil
		}
	case model.ResourceTypeDatabaseProxy:
		var technologySubtype, host, role, version string
		var port int
		err = q.QueryRowContext(ctx, `select technology_subtype, host, port, role, version from resource_profiles_database_proxy where resource_id = ?`, id).Scan(&technologySubtype, &host, &port, &role, &version)
		if err == nil {
			return map[string]any{"technologySubtype": technologySubtype, "host": host, "port": port, "role": role, "version": version}, nil
		}
	case model.ResourceTypeVirtualIP:
		var ipAddress string
		err = q.QueryRowContext(ctx, `select ip_address from resource_profiles_virtual_ip where resource_id = ?`, id).Scan(&ipAddress)
		if err == nil {
			return map[string]any{"ipAddress": ipAddress}, nil
		}
	case model.ResourceTypeControlPlaneComponent:
		var componentSubtype, endpoint, version, role string
		err = q.QueryRowContext(ctx, `select component_subtype, endpoint, version, role from resource_profiles_control_plane_component where resource_id = ?`, id).Scan(&componentSubtype, &endpoint, &version, &role)
		if err == nil {
			return map[string]any{"componentSubtype": componentSubtype, "endpoint": endpoint, "version": version, "role": role}, nil
		}
	default:
		return map[string]any{}, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{}, nil
	}
	return nil, fmt.Errorf("fetch %s profile: %w", resourceType, err)
}

const (
	upsertHostProfileSQL = `INSERT INTO resource_profiles_host (resource_id, hostname, ip_address, os_name, spec)
		 VALUES (?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE hostname = VALUES(hostname), ip_address = VALUES(ip_address), os_name = VALUES(os_name)`

	upsertDatabaseInstanceProfileSQL = `INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec)
		 VALUES (?, ?, ?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE engine = VALUES(engine), version = VALUES(version), host = VALUES(host), port = VALUES(port), role = VALUES(role)`

	upsertDatabaseClusterProfileSQL = `INSERT INTO resource_profiles_database_cluster (resource_id, engine, topology_mode, primary_endpoint, spec)
		 VALUES (?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE engine = VALUES(engine), topology_mode = VALUES(topology_mode), primary_endpoint = VALUES(primary_endpoint)`

	upsertServiceProfileSQL = `INSERT INTO resource_profiles_service (resource_id, system_name, repository_url, runtime_env, spec)
		 VALUES (?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE system_name = VALUES(system_name), repository_url = VALUES(repository_url), runtime_env = VALUES(runtime_env)`

	upsertDomainNameProfileSQL = `INSERT INTO resource_profiles_domain_name (resource_id, fqdn, spec)
		 VALUES (?, ?, '{}')
		 ON DUPLICATE KEY UPDATE fqdn = VALUES(fqdn)`

	upsertVirtualIPProfileSQL = `INSERT INTO resource_profiles_virtual_ip (resource_id, ip_address, spec)
		 VALUES (?, ?, '{}')
		 ON DUPLICATE KEY UPDATE ip_address = VALUES(ip_address)`

	// patch statements merge submitted fields (COALESCE) and create the row
	// when absent; omitted fields keep their current values. Each pointer
	// argument appears twice: once for the INSERT branch, once for UPDATE.
	patchHostProfileSQL = `INSERT INTO resource_profiles_host (resource_id, hostname, ip_address, os_name, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE hostname = COALESCE(?, hostname), ip_address = COALESCE(?, ip_address), os_name = COALESCE(?, os_name)`

	patchDatabaseInstanceProfileSQL = `INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, 0), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE engine = COALESCE(?, engine), version = COALESCE(?, version), host = COALESCE(?, host), port = COALESCE(?, port), role = COALESCE(?, role)`

	patchDatabaseClusterProfileSQL = `INSERT INTO resource_profiles_database_cluster (resource_id, engine, topology_mode, primary_endpoint, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE engine = COALESCE(?, engine), topology_mode = COALESCE(?, topology_mode), primary_endpoint = COALESCE(?, primary_endpoint)`

	patchServiceProfileSQL = `INSERT INTO resource_profiles_service (resource_id, system_name, repository_url, runtime_env, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE system_name = COALESCE(?, system_name), repository_url = COALESCE(?, repository_url), runtime_env = COALESCE(?, runtime_env)`

	patchDomainNameProfileSQL = `INSERT INTO resource_profiles_domain_name (resource_id, fqdn, spec)
		 VALUES (?, COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE fqdn = COALESCE(?, fqdn)`
	upsertDatabaseProxyProfileSQL = `INSERT INTO resource_profiles_database_proxy (resource_id, technology_subtype, host, port, role, version, spec)
		 VALUES (?, ?, ?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE technology_subtype = VALUES(technology_subtype), host = VALUES(host), port = VALUES(port), role = VALUES(role), version = VALUES(version)`

	patchVirtualIPProfileSQL = `INSERT INTO resource_profiles_virtual_ip (resource_id, ip_address, spec)
		 VALUES (?, COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE ip_address = COALESCE(?, ip_address)`
	upsertControlPlaneComponentProfileSQL = `INSERT INTO resource_profiles_control_plane_component (resource_id, component_subtype, endpoint, version, role, spec)
		 VALUES (?, ?, ?, ?, ?, '{}')
		 ON DUPLICATE KEY UPDATE component_subtype = VALUES(component_subtype), endpoint = VALUES(endpoint), version = VALUES(version), role = VALUES(role)`

	patchDatabaseProxyProfileSQL = `INSERT INTO resource_profiles_database_proxy (resource_id, technology_subtype, host, port, role, version, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, 0), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE technology_subtype = COALESCE(?, technology_subtype), host = COALESCE(?, host), port = COALESCE(?, port), role = COALESCE(?, role), version = COALESCE(?, version)`

	patchControlPlaneComponentProfileSQL = `INSERT INTO resource_profiles_control_plane_component (resource_id, component_subtype, endpoint, version, role, spec)
		 VALUES (?, COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), COALESCE(?, ''), '{}')
		 ON DUPLICATE KEY UPDATE component_subtype = COALESCE(?, component_subtype), endpoint = COALESCE(?, endpoint), version = COALESCE(?, version), role = COALESCE(?, role)`
)

// upsertProfileTx writes the typed profile row inside the create-with-profile
// transaction. The per-type field dispatch mirrors ProfileService.writeProfile
// in internal/service/profile_service.go; keep the two mappings in sync.
func upsertProfileTx(ctx context.Context, tx *sql.Tx, resourceID uint64, resourceType model.ResourceType, fields map[string]any) error {
	switch resourceType {
	case model.ResourceTypeHost:
		_, err := tx.ExecContext(ctx, upsertHostProfileSQL, resourceID,
			profileFieldString(fields, "hostname"), profileFieldString(fields, "ipAddress"), profileFieldString(fields, "osName"))
		return err
	case model.ResourceTypeDatabaseInstance:
		_, err := tx.ExecContext(ctx, upsertDatabaseInstanceProfileSQL, resourceID,
			profileFieldString(fields, "engine"), profileFieldString(fields, "version"),
			profileFieldString(fields, "host"), profileFieldInt(fields, "port"), profileFieldString(fields, "role"))
		return err
	case model.ResourceTypeDatabaseCluster:
		_, err := tx.ExecContext(ctx, upsertDatabaseClusterProfileSQL, resourceID,
			profileFieldString(fields, "engine"), profileFieldString(fields, "topologyMode"), profileFieldString(fields, "primaryEndpoint"))
		return err
	case model.ResourceTypeService:
		_, err := tx.ExecContext(ctx, upsertServiceProfileSQL, resourceID,
			profileFieldString(fields, "systemName"), profileFieldString(fields, "repositoryUrl"), profileFieldString(fields, "runtimeEnv"))
		return err
	case model.ResourceTypeDomainName:
		_, err := tx.ExecContext(ctx, upsertDomainNameProfileSQL, resourceID, profileFieldString(fields, "fqdn"))
		return err
	case model.ResourceTypeDatabaseProxy:
		_, err := tx.ExecContext(ctx, upsertDatabaseProxyProfileSQL, resourceID,
			profileFieldString(fields, "technologySubtype"), profileFieldString(fields, "host"),
			profileFieldInt(fields, "port"), profileFieldString(fields, "role"), profileFieldString(fields, "version"))
		return err
	case model.ResourceTypeVirtualIP:
		_, err := tx.ExecContext(ctx, upsertVirtualIPProfileSQL, resourceID, profileFieldString(fields, "ipAddress"))
		return err
	case model.ResourceTypeControlPlaneComponent:
		_, err := tx.ExecContext(ctx, upsertControlPlaneComponentProfileSQL, resourceID,
			profileFieldString(fields, "componentSubtype"), profileFieldString(fields, "endpoint"),
			profileFieldString(fields, "version"), profileFieldString(fields, "role"))
		return err
	default:
		return service.ErrProfileNotSupported
	}
}

func profileFieldString(fields map[string]any, key string) string {
	v, ok := fields[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return fmt.Sprintf("%v", v)
	}
	return s
}

func profileFieldInt(fields map[string]any, key string) int {
	v, ok := fields[key]
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		v, err := n.Int64()
		if err == nil {
			return int(v)
		}
		return 0
	default:
		return 0
	}
}

// profileFieldStringPtr returns nil when the key is absent (field omitted)
// and a pointer to the value otherwise, so a single COALESCE statement can
// distinguish "omit" from "set to empty".
func profileFieldStringPtr(fields map[string]any, key string) *string {
	if _, ok := fields[key]; !ok {
		return nil
	}
	s := profileFieldString(fields, key)
	return &s
}

// profileFieldIntPtr is the integer counterpart of profileFieldStringPtr.
func profileFieldIntPtr(fields map[string]any, key string) *int {
	if _, ok := fields[key]; !ok {
		return nil
	}
	n := profileFieldInt(fields, key)
	return &n
}

// PatchProfile merges the submitted profile fields in a single atomic
// statement: nil pointers leave the stored value unchanged, non-nil values
// are written (explicit empty/zero values honored), and the row is created
// when absent. The per-type field dispatch mirrors ProfileService.writeProfile
// in internal/service/profile_service.go; keep the two mappings in sync.
type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (r *ResourceRepository) PatchProfile(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any) error {
	if err := patchProfile(ctx, r.db, resourceID, resourceType, fields); err != nil {
		return err
	}
	r.notifyReadModel(ctx)
	return nil
}

func patchProfile(ctx context.Context, execer sqlExecer, resourceID uint64, resourceType model.ResourceType, fields map[string]any) error {
	switch resourceType {
	case model.ResourceTypeHost:
		hostname := profileFieldStringPtr(fields, "hostname")
		ipAddress := profileFieldStringPtr(fields, "ipAddress")
		osName := profileFieldStringPtr(fields, "osName")
		_, err := execer.ExecContext(ctx, patchHostProfileSQL, resourceID, hostname, ipAddress, osName, hostname, ipAddress, osName)
		return err
	case model.ResourceTypeDatabaseInstance:
		engine := profileFieldStringPtr(fields, "engine")
		version := profileFieldStringPtr(fields, "version")
		host := profileFieldStringPtr(fields, "host")
		port := profileFieldIntPtr(fields, "port")
		role := profileFieldStringPtr(fields, "role")
		_, err := execer.ExecContext(ctx, patchDatabaseInstanceProfileSQL, resourceID, engine, version, host, port, role, engine, version, host, port, role)
		return err
	case model.ResourceTypeDatabaseCluster:
		engine := profileFieldStringPtr(fields, "engine")
		topologyMode := profileFieldStringPtr(fields, "topologyMode")
		primaryEndpoint := profileFieldStringPtr(fields, "primaryEndpoint")
		_, err := execer.ExecContext(ctx, patchDatabaseClusterProfileSQL, resourceID, engine, topologyMode, primaryEndpoint, engine, topologyMode, primaryEndpoint)
		return err
	case model.ResourceTypeService:
		systemName := profileFieldStringPtr(fields, "systemName")
		repositoryUrl := profileFieldStringPtr(fields, "repositoryUrl")
		runtimeEnv := profileFieldStringPtr(fields, "runtimeEnv")
		_, err := execer.ExecContext(ctx, patchServiceProfileSQL, resourceID, systemName, repositoryUrl, runtimeEnv, systemName, repositoryUrl, runtimeEnv)
		return err
	case model.ResourceTypeDomainName:
		fqdn := profileFieldStringPtr(fields, "fqdn")
		_, err := execer.ExecContext(ctx, patchDomainNameProfileSQL, resourceID, fqdn, fqdn)
		return err
	case model.ResourceTypeDatabaseProxy:
		technologySubtype := profileFieldStringPtr(fields, "technologySubtype")
		host := profileFieldStringPtr(fields, "host")
		port := profileFieldIntPtr(fields, "port")
		role := profileFieldStringPtr(fields, "role")
		version := profileFieldStringPtr(fields, "version")
		_, err := execer.ExecContext(ctx, patchDatabaseProxyProfileSQL, resourceID, technologySubtype, host, port, role, version, technologySubtype, host, port, role, version)
		return err
	case model.ResourceTypeVirtualIP:
		ipAddress := profileFieldStringPtr(fields, "ipAddress")
		_, err := execer.ExecContext(ctx, patchVirtualIPProfileSQL, resourceID, ipAddress, ipAddress)
		return err
	case model.ResourceTypeControlPlaneComponent:
		componentSubtype := profileFieldStringPtr(fields, "componentSubtype")
		endpoint := profileFieldStringPtr(fields, "endpoint")
		version := profileFieldStringPtr(fields, "version")
		role := profileFieldStringPtr(fields, "role")
		_, err := execer.ExecContext(ctx, patchControlPlaneComponentProfileSQL, resourceID, componentSubtype, endpoint, version, role, componentSubtype, endpoint, version, role)
		return err
	default:
		return service.ErrProfileNotSupported
	}
}

func (r *ResourceRepository) UpsertHostProfile(ctx context.Context, resourceID uint64, hostname, ipAddress, osName string) error {
	_, err := r.db.ExecContext(ctx, upsertHostProfileSQL, resourceID, hostname, ipAddress, osName)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) UpsertDatabaseInstanceProfile(ctx context.Context, resourceID uint64, engine, version, host string, port int, role string) error {
	_, err := r.db.ExecContext(ctx, upsertDatabaseInstanceProfileSQL, resourceID, engine, version, host, port, role)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) UpsertDatabaseClusterProfile(ctx context.Context, resourceID uint64, engine, topologyMode, primaryEndpoint string) error {
	_, err := r.db.ExecContext(ctx, upsertDatabaseClusterProfileSQL, resourceID, engine, topologyMode, primaryEndpoint)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) UpsertServiceProfile(ctx context.Context, resourceID uint64, systemName, repositoryUrl, runtimeEnv string) error {
	_, err := r.db.ExecContext(ctx, upsertServiceProfileSQL, resourceID, systemName, repositoryUrl, runtimeEnv)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) UpsertDomainNameProfile(ctx context.Context, resourceID uint64, fqdn string) error {
	_, err := r.db.ExecContext(ctx, upsertDomainNameProfileSQL, resourceID, fqdn)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) UpsertDatabaseProxyProfile(ctx context.Context, resourceID uint64, technologySubtype, host string, port int, role, version string) error {
	_, err := r.db.ExecContext(ctx, upsertDatabaseProxyProfileSQL, resourceID, technologySubtype, host, port, role, version)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) UpsertVirtualIPProfile(ctx context.Context, resourceID uint64, ipAddress string) error {
	_, err := r.db.ExecContext(ctx, upsertVirtualIPProfileSQL, resourceID, ipAddress)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) UpsertControlPlaneComponentProfile(ctx context.Context, resourceID uint64, componentSubtype, endpoint, version, role string) error {
	_, err := r.db.ExecContext(ctx, upsertControlPlaneComponentProfileSQL, resourceID, componentSubtype, endpoint, version, role)
	if err == nil {
		r.notifyReadModel(ctx)
	}
	return err
}

func (r *ResourceRepository) DeleteProfile(ctx context.Context, resourceID uint64, resourceType string) error {
	if err := deleteProfile(ctx, r.db, resourceID, resourceType); err != nil {
		return err
	}
	r.notifyReadModel(ctx)
	return nil
}

func deleteProfile(ctx context.Context, execer sqlExecer, resourceID uint64, resourceType string) error {
	tableMap := map[string]string{
		"host":                    "resource_profiles_host",
		"database_instance":       "resource_profiles_database_instance",
		"database_cluster":        "resource_profiles_database_cluster",
		"service":                 "resource_profiles_service",
		"domain_name":             "resource_profiles_domain_name",
		"virtual_ip":              "resource_profiles_virtual_ip",
		"database_proxy":          "resource_profiles_database_proxy",
		"control_plane_component": "resource_profiles_control_plane_component",
	}
	table, ok := tableMap[resourceType]
	if !ok {
		return nil
	}
	_, err := execer.ExecContext(ctx, "DELETE FROM "+table+" WHERE resource_id = ?", resourceID)
	return err
}

func (r *ResourceRepository) PutProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, actorUserID uint64, eventType string) error {
	return r.mutateProfileWithAudit(ctx, resourceID, resourceType, fields, actorUserID, eventType, "put")
}

func (r *ResourceRepository) PatchProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, actorUserID uint64, eventType string) error {
	return r.mutateProfileWithAudit(ctx, resourceID, resourceType, fields, actorUserID, eventType, "patch")
}

func (r *ResourceRepository) DeleteProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, actorUserID uint64, eventType string) error {
	return r.mutateProfileWithAudit(ctx, resourceID, resourceType, nil, actorUserID, eventType, "delete")
}

func (r *ResourceRepository) mutateProfileWithAudit(ctx context.Context, resourceID uint64, resourceType model.ResourceType, fields map[string]any, actorUserID uint64, eventType, mutation string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin inventory profile transaction: %w", err)
	}
	defer tx.Rollback()
	if _, err := getResourceForUpdate(ctx, tx, resourceID); err != nil {
		return err
	}
	before, err := fetchProfile(ctx, tx, resourceID, resourceType)
	if err != nil {
		return err
	}
	switch mutation {
	case "put":
		err = upsertProfileTx(ctx, tx, resourceID, resourceType, fields)
	case "patch":
		err = patchProfile(ctx, tx, resourceID, resourceType, fields)
	case "delete":
		err = deleteProfile(ctx, tx, resourceID, string(resourceType))
	default:
		return fmt.Errorf("unsupported profile mutation %q", mutation)
	}
	if err != nil {
		return fmt.Errorf("%s inventory profile: %w", mutation, err)
	}
	after, err := fetchProfile(ctx, tx, resourceID, resourceType)
	if err != nil {
		return err
	}
	if err := insertInventoryAuditTx(ctx, tx, actorUserID, resourceID, eventType, auditMapChanges("profile.", before, after)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit inventory profile transaction: %w", err)
	}
	r.notifyReadModel(ctx)
	return nil
}

func (r *ResourceRepository) attachProfileSummaries(ctx context.Context, items []model.Resource) error {
	if len(items) == 0 {
		return nil
	}
	index := make(map[uint64]int, len(items))
	byType := map[model.ResourceType][]uint64{}
	for i := range items {
		index[items[i].ID] = i
		switch items[i].ResourceType {
		case model.ResourceTypeDatabaseInstance, model.ResourceTypeDatabaseCluster,
			model.ResourceTypeHost, model.ResourceTypeService, model.ResourceTypeDatabaseProxy:
			byType[items[i].ResourceType] = append(byType[items[i].ResourceType], items[i].ID)
		}
	}
	for typ, ids := range byType {
		if err := r.loadProfileSummariesByType(ctx, typ, ids, items, index); err != nil {
			return err
		}
	}
	return nil
}

func (r *ResourceRepository) loadProfileSummariesByType(ctx context.Context, typ model.ResourceType, ids []uint64, items []model.Resource, index map[uint64]int) error {
	if len(ids) == 0 {
		return nil
	}
	args := uint64Args(ids)
	in := buildInClause(len(ids))
	var (
		query string
		scan  func(rows *sql.Rows) (uint64, *model.ProfileSummary, error)
	)
	switch typ {
	case model.ResourceTypeDatabaseInstance:
		query = `select resource_id, engine, version, host, port, role from resource_profiles_database_instance where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var engine, version, host, role string
			var port int
			if err := rows.Scan(&id, &engine, &version, &host, &port, &role); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: host, Port: port, Engine: engine, Version: version, Role: role}, nil
		}
	case model.ResourceTypeDatabaseCluster:
		query = `select resource_id, engine from resource_profiles_database_cluster where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var engine string
			if err := rows.Scan(&id, &engine); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Engine: engine}, nil
		}
	case model.ResourceTypeHost:
		query = `select resource_id, hostname, ip_address from resource_profiles_host where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var hostname, ipAddress string
			if err := rows.Scan(&id, &hostname, &ipAddress); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: hostname, IP: ipAddress}, nil
		}
	case model.ResourceTypeService:
		query = `select resource_id, system_name from resource_profiles_service where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var systemName string
			if err := rows.Scan(&id, &systemName); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: systemName}, nil
		}
	case model.ResourceTypeDatabaseProxy:
		query = `select resource_id, host, port, role, version from resource_profiles_database_proxy where resource_id in (` + in + `)`
		scan = func(rows *sql.Rows) (uint64, *model.ProfileSummary, error) {
			var id uint64
			var host, role, version string
			var port int
			if err := rows.Scan(&id, &host, &port, &role, &version); err != nil {
				return 0, nil, err
			}
			return id, &model.ProfileSummary{Hostname: host, Port: port, Role: role, Version: version}, nil
		}
	default:
		return nil
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("list %s profile summaries: %w", typ, err)
	}
	defer rows.Close()
	for rows.Next() {
		id, summary, err := scan(rows)
		if err != nil {
			return err
		}
		if i, ok := index[id]; ok {
			items[i].ProfileSummary = summary
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if typ == model.ResourceTypeDatabaseCluster {
		return r.attachClusterNodeCounts(ctx, ids, items, index)
	}
	return nil
}

func (r *ResourceRepository) attachClusterNodeCounts(ctx context.Context, clusterIDs []uint64, items []model.Resource, index map[uint64]int) error {
	rows, err := r.db.QueryContext(ctx,
		`select to_resource_id, count(*) from resource_relations where relation_type = 'member_of' and to_resource_id in (`+buildInClause(len(clusterIDs))+`) group by to_resource_id`,
		uint64Args(clusterIDs)...)
	if err != nil {
		return fmt.Errorf("list cluster node counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var clusterID uint64
		var nodeCount int
		if err := rows.Scan(&clusterID, &nodeCount); err != nil {
			return err
		}
		if i, ok := index[clusterID]; ok && items[i].ProfileSummary != nil {
			items[i].ProfileSummary.NodeCount = nodeCount
		}
	}
	return rows.Err()
}

func (r *ResourceRepository) buildProfileSummary(ctx context.Context, resourceID uint64, resourceType model.ResourceType) *model.ProfileSummary {
	switch resourceType {
	case model.ResourceTypeDatabaseInstance:
		return r.buildInstanceProfileSummary(ctx, resourceID)
	case model.ResourceTypeDatabaseCluster:
		return r.buildClusterProfileSummary(ctx, resourceID)
	case model.ResourceTypeHost:
		return r.buildHostProfileSummary(ctx, resourceID)
	case model.ResourceTypeService:
		return r.buildServiceProfileSummary(ctx, resourceID)
	case model.ResourceTypeDatabaseProxy:
		return r.buildDatabaseProxyProfileSummary(ctx, resourceID)
	default:
		return nil
	}
}

func (r *ResourceRepository) buildInstanceProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var engine, version, host, role string
	var port int
	err := r.db.QueryRowContext(ctx,
		`select engine, version, host, port, role from resource_profiles_database_instance where resource_id = ?`,
		id,
	).Scan(&engine, &version, &host, &port, &role)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: host,
		Port:     port,
		Engine:   engine,
		Version:  version,
		Role:     role,
	}
}

func (r *ResourceRepository) buildClusterProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var engine string
	err := r.db.QueryRowContext(ctx,
		`select engine from resource_profiles_database_cluster where resource_id = ?`,
		id,
	).Scan(&engine)
	if err != nil {
		return nil
	}
	var nodeCount int
	r.db.QueryRowContext(ctx,
		`select count(*) from resource_relations where to_resource_id = ? and relation_type = 'member_of'`,
		id,
	).Scan(&nodeCount)
	return &model.ProfileSummary{
		Engine:    engine,
		NodeCount: nodeCount,
	}
}

func (r *ResourceRepository) buildHostProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var hostname, ipAddress string
	err := r.db.QueryRowContext(ctx,
		`select hostname, ip_address from resource_profiles_host where resource_id = ?`,
		id,
	).Scan(&hostname, &ipAddress)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: hostname,
		IP:       ipAddress,
	}
}

func (r *ResourceRepository) buildServiceProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var systemName string
	err := r.db.QueryRowContext(ctx,
		`select system_name from resource_profiles_service where resource_id = ?`,
		id,
	).Scan(&systemName)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: systemName,
	}
}

func (r *ResourceRepository) buildDatabaseProxyProfileSummary(ctx context.Context, id uint64) *model.ProfileSummary {
	var host, role, version string
	var port int
	err := r.db.QueryRowContext(ctx,
		`select host, port, role, version from resource_profiles_database_proxy where resource_id = ?`,
		id,
	).Scan(&host, &port, &role, &version)
	if err != nil {
		return nil
	}
	return &model.ProfileSummary{
		Hostname: host,
		Port:     port,
		Role:     role,
		Version:  version,
	}
}
