package dbdiag

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// PGPrivilegeSummary captures read-only role flags and privilege probe outcomes
// for a PostgreSQL diagnostic or remediation account.
type PGPrivilegeSummary struct {
	SessionUser                string
	CurrentUser                string
	RolSuper                   bool
	RolCreateRole              bool
	RolCreateDB                bool
	RolBypassRLS               bool
	HasReadAllStats            bool
	HasMonitor                 bool
	HasSignalBackend           bool
	HasExecuteServerProgram    bool
	HasReadServerFiles         bool
	HasWriteServerFiles        bool
	HasNonCatalogTableWrite    bool
	HasNonCatalogSchemaAdd     bool
	HasPG14DefaultPublicCreate bool
	TableWriteCheckFailed      bool
	SchemaCreateCheckFailed    bool
}

// PGPrivilegeAssessment distinguishes verified clean accounts, genuinely
// overprivileged accounts, and indeterminate catalog inspections.
type PGPrivilegeAssessment struct {
	Overprivileged bool
	Indeterminate  bool
	Warnings       []string
}

// DetectPGServerInfo reads PostgreSQL server_version_num and version() without
// executing any write or privileged statement.
func DetectPGServerInfo(ctx context.Context, conn *pgx.Conn) (ServerInfo, error) {
	var verNumStr, verFull string
	if err := conn.QueryRow(ctx, `SELECT current_setting('server_version_num'), version()`).Scan(&verNumStr, &verFull); err != nil {
		return ServerInfo{Flavor: model.DBDiagFlavorUnknown}, err
	}
	major, minor := parsePGVersionNum(verNumStr)
	return ServerInfo{
		Flavor:         model.DBDiagFlavorPostgreSQL,
		Version:        sanitizeBoundedText(verFull, maxVersionStringLen),
		VersionComment: "PostgreSQL",
		Major:          major,
		Minor:          minor,
	}, nil
}

func parsePGVersionNum(raw string) (int, int) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, 0
	}
	return n / 10000, n % 10000
}

// InspectPGPrivileges queries pg_roles, built-in monitoring/execution role
// memberships, and non-catalog table/schema write privileges so rolsuper=false
// alone is never blindly trusted.
func InspectPGPrivileges(ctx context.Context, conn *pgx.Conn) (PGPrivilegeSummary, error) {
	var p PGPrivilegeSummary
	if err := conn.QueryRow(ctx, `
		SELECT session_user,
		       current_user,
		       COALESCE(r.rolsuper, false),
		       COALESCE(r.rolcreaterole, false),
		       COALESCE(r.rolcreatedb, false),
		       COALESCE(r.rolbypassrls, false),
		       pg_has_role(current_user, 'pg_read_all_stats', 'USAGE'),
		       pg_has_role(current_user, 'pg_monitor', 'USAGE'),
		       pg_has_role(current_user, 'pg_signal_backend', 'USAGE'),
		       pg_has_role(current_user, 'pg_execute_server_program', 'USAGE'),
		       pg_has_role(current_user, 'pg_read_server_files', 'USAGE'),
		       pg_has_role(current_user, 'pg_write_server_files', 'USAGE')
		FROM pg_catalog.pg_roles r
		WHERE r.rolname = current_user
	`).Scan(
		&p.SessionUser, &p.CurrentUser,
		&p.RolSuper, &p.RolCreateRole, &p.RolCreateDB, &p.RolBypassRLS,
		&p.HasReadAllStats, &p.HasMonitor, &p.HasSignalBackend,
		&p.HasExecuteServerProgram, &p.HasReadServerFiles, &p.HasWriteServerFiles,
	); err != nil {
		return p, err
	}

	if err := conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relkind IN ('r', 'p', 'v', 'm')
			  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND n.nspname NOT LIKE 'pg_toast%'
			  AND n.nspname NOT LIKE 'pg_temp%'
			  AND (
				  has_table_privilege(current_user, c.oid, 'INSERT')
				  OR has_table_privilege(current_user, c.oid, 'UPDATE')
				  OR has_table_privilege(current_user, c.oid, 'DELETE')
				  OR has_table_privilege(current_user, c.oid, 'TRUNCATE')
			  )
		)
	`).Scan(&p.HasNonCatalogTableWrite); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return p, err
		}
		p.TableWriteCheckFailed = true
	}

	if err := conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_namespace n
			WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
			  AND n.nspname NOT LIKE 'pg_toast%'
			  AND n.nspname NOT LIKE 'pg_temp%'
			  AND has_schema_privilege(current_user, n.oid, 'CREATE')
			  AND NOT (
				  n.nspname = 'public'
				  AND current_setting('server_version_num')::int < 150000
				  AND has_schema_privilege('public', n.oid, 'CREATE')
				  AND NOT EXISTS (
					  SELECT 1
					  FROM unnest(COALESCE(n.nspacl, ARRAY[]::aclitem[])) AS acl
					  WHERE split_part(acl::text, '=', 1) = current_user
					    AND split_part(split_part(acl::text, '=', 2), '/', 1) LIKE '%C%'
				  )
			  )
		),
		EXISTS (
			SELECT 1
			FROM pg_catalog.pg_namespace n
			WHERE n.nspname = 'public'
			  AND current_setting('server_version_num')::int < 150000
			  AND has_schema_privilege(current_user, n.oid, 'CREATE')
			  AND has_schema_privilege('public', n.oid, 'CREATE')
		)
	`).Scan(&p.HasNonCatalogSchemaAdd, &p.HasPG14DefaultPublicCreate); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return p, err
		}
		p.SchemaCreateCheckFailed = true
	}

	return p, nil
}

// EvaluatePGPrivilegeAssessment classifies a PostgreSQL account into
// overprivileged, indeterminate (when mandatory catalog inspection failed),
// and sanitized hardening warnings.
func EvaluatePGPrivilegeAssessment(p PGPrivilegeSummary, credKind string) PGPrivilegeAssessment {
	var warnings []string
	overprivileged := false
	indeterminate := false

	if p.RolSuper {
		overprivileged = true
		warnings = append(warnings, "role has PostgreSQL SUPERUSER attribute")
	}
	if p.RolCreateRole {
		overprivileged = true
		warnings = append(warnings, "role has CREATEROLE attribute")
	}
	if p.RolCreateDB {
		overprivileged = true
		warnings = append(warnings, "role has CREATEDB attribute")
	}
	if p.RolBypassRLS {
		overprivileged = true
		warnings = append(warnings, "role has BYPASSRLS attribute")
	}
	if p.HasExecuteServerProgram {
		overprivileged = true
		warnings = append(warnings, "role is a member of pg_execute_server_program")
	}
	if p.HasWriteServerFiles {
		overprivileged = true
		warnings = append(warnings, "role is a member of pg_write_server_files")
	}
	if p.HasNonCatalogTableWrite {
		overprivileged = true
		warnings = append(warnings, "role holds DML write privileges (INSERT/UPDATE/DELETE/TRUNCATE) on non-catalog tables")
	}
	if p.TableWriteCheckFailed {
		indeterminate = true
		warnings = append(warnings, "unable to verify non-catalog table write privileges; catalog inspection failed")
	}
	if p.SchemaCreateCheckFailed {
		indeterminate = true
		warnings = append(warnings, "unable to verify non-catalog schema CREATE privileges; catalog inspection failed")
	}

	if credKind == model.DBDiagCredKindDiagnosticRO {
		if p.HasReadServerFiles {
			overprivileged = true
			warnings = append(warnings, "diagnostic_ro role is a member of pg_read_server_files")
		}
		if p.HasNonCatalogSchemaAdd {
			overprivileged = true
			warnings = append(warnings, "diagnostic_ro role holds CREATE privilege on non-catalog schema")
		} else if p.HasPG14DefaultPublicCreate {
			warnings = append(warnings, "diagnostic_ro role inherits PostgreSQL 14 default PUBLIC CREATE on schema public; run REVOKE CREATE ON SCHEMA public FROM PUBLIC to harden")
		}
		if p.HasSignalBackend {
			overprivileged = true
			warnings = append(warnings, "diagnostic_ro role holds pg_signal_backend; reserve signaling for a separate remediation_kill role")
		}
		if !p.HasReadAllStats && !p.HasMonitor {
			warnings = append(warnings, "missing pg_read_all_stats or pg_monitor role; cross-session stats will be hidden")
		}
	} else if credKind == model.DBDiagCredKindRemediationKill {
		if !p.HasSignalBackend && !p.RolSuper {
			warnings = append(warnings, "remediation_kill role is missing pg_signal_backend membership")
		}
	}

	if warnings == nil {
		warnings = []string{}
	}
	return PGPrivilegeAssessment{
		Overprivileged: overprivileged,
		Indeterminate:  indeterminate,
		Warnings:       warnings,
	}
}

// EvaluatePGPrivileges determines whether a PostgreSQL diagnostic or
// remediation account exceeds least-privilege policy and returns sanitized
// warnings without echoing any credentials or host secrets.
func EvaluatePGPrivileges(p PGPrivilegeSummary, credKind string) (bool, []string) {
	a := EvaluatePGPrivilegeAssessment(p, credKind)
	return a.Overprivileged, a.Warnings
}

// ProbePGCapabilities checks PostgreSQL least-privilege roles and probes each
// diagnostic panel honestly, distinguishing pg_stat_statements extension
// absence, preload omission, compute_query_id=off, and permission denial.
func ProbePGCapabilities(ctx context.Context, conn *pgx.Conn, info ServerInfo, credKind string) (ProbeResult, error) {
	caps := model.UnknownDBDiagCapabilities()
	caps.Galera = model.DBDiagCapUnsupported
	caps.Slots = model.DBDiagCapUnknown
	caps.Bloat = model.DBDiagCapUnknown

	privs, err := InspectPGPrivileges(ctx, conn)
	if err != nil {
		return ProbeResult{}, err
	}
	assessment := EvaluatePGPrivilegeAssessment(privs, credKind)
	overprivileged := assessment.Overprivileged
	warnings := assessment.Warnings
	if info.Major > 0 && (info.Major < 14 || info.Major > 17) {
		warnings = append(warnings, fmt.Sprintf("PostgreSQL major version %d is outside tested 14-17 range", info.Major))
	}

	hasStatsRole := privs.HasReadAllStats || privs.HasMonitor || privs.RolSuper
	if !hasStatsRole {
		caps.Sessions = model.DBDiagCapDenied
		caps.Locks = model.DBDiagCapDenied
		caps.Replication = model.DBDiagCapDenied
	} else {
		sc, err := probePGQueryCap(ctx, conn, `SELECT pid FROM pg_catalog.pg_stat_activity LIMIT 1`)
		if err != nil {
			return ProbeResult{}, err
		}
		caps.Sessions = sc

		lc, err := probePGQueryCap(ctx, conn, `SELECT locktype FROM pg_catalog.pg_locks LIMIT 1`)
		if err != nil {
			return ProbeResult{}, err
		}
		caps.Locks = combineCapabilities(sc, lc)

		rc, err := probePGQueryCap(ctx, conn, `SELECT pg_is_in_recovery()`)
		if err != nil {
			return ProbeResult{}, err
		}
		caps.Replication = rc
	}

	slotCap, err := probePGQueryCap(ctx, conn, `SELECT slot_name FROM pg_catalog.pg_replication_slots LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	caps.Slots = slotCap

	dlCap, err := probePGQueryCap(ctx, conn, `SELECT deadlocks FROM pg_catalog.pg_stat_database LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	caps.Deadlocks = dlCap

	bloatCap, err := probePGQueryCap(ctx, conn, `SELECT n_dead_tup FROM pg_catalog.pg_stat_user_tables LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	xidCap, err := probePGQueryCap(ctx, conn, `SELECT datname, age(datfrozenxid) FROM pg_catalog.pg_database LIMIT 1`)
	if err != nil {
		return ProbeResult{}, err
	}
	caps.Bloat = combineCapabilities(bloatCap, xidCap)

	sdCap, sdWarn, err := probePGStatStatementsCapability(ctx, conn)
	if err != nil {
		return ProbeResult{}, err
	}
	caps.SlowDigests = sdCap
	if sdWarn != "" {
		warnings = append(warnings, sdWarn)
	}

	return ProbeResult{
		Server:         info,
		Capabilities:   caps,
		Overprivileged: overprivileged,
		Indeterminate:  assessment.Indeterminate,
		Warnings:       warnings,
	}, nil
}

func probePGStatStatementsCapability(ctx context.Context, conn *pgx.Conn) (string, string, error) {
	extSchema, found, err := lookupPGStatStatementsSchema(ctx, conn)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return model.DBDiagCapUnknown, "", err
		}
		if isPGPermissionDenied(err) {
			return model.DBDiagCapDenied, "permission denied reading pg_extension for pg_stat_statements", nil
		}
		return model.DBDiagCapUnknown, "", nil
	}
	if !found {
		return model.DBDiagCapUnsupported, "pg_stat_statements extension is not installed", nil
	}

	var preload sql.NullString
	if err := conn.QueryRow(ctx, `SELECT current_setting('shared_preload_libraries', true)`).Scan(&preload); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return model.DBDiagCapUnknown, "", err
		}
	} else if preload.Valid && !strings.Contains(strings.ToLower(preload.String), "pg_stat_statements") {
		return model.DBDiagCapDisabled, "pg_stat_statements is installed but not listed in shared_preload_libraries", nil
	}

	var computeQID sql.NullString
	if err := conn.QueryRow(ctx, `SELECT current_setting('compute_query_id', true)`).Scan(&computeQID); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return model.DBDiagCapUnknown, "", err
		}
	} else if computeQID.Valid && strings.EqualFold(strings.TrimSpace(computeQID.String), "off") {
		return model.DBDiagCapDisabled, "compute_query_id is off; pg_stat_statements digest tracking is disabled", nil
	}

	ident := pgx.Identifier{extSchema, "pg_stat_statements"}.Sanitize()
	rows, qErr := conn.Query(ctx, `SELECT queryid FROM `+ident+` LIMIT 1`)
	if qErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(qErr) {
			return model.DBDiagCapUnknown, "", qErr
		}
		if isPGPermissionDenied(qErr) {
			return model.DBDiagCapDenied, "permission denied querying pg_stat_statements", nil
		}
		if isPGPrerequisiteState(qErr) {
			return model.DBDiagCapDisabled, "pg_stat_statements must be loaded via shared_preload_libraries", nil
		}
		if isPGUndefinedObject(qErr) {
			return model.DBDiagCapUnsupported, "pg_stat_statements view is unavailable", nil
		}
		return model.DBDiagCapUnknown, "", nil
	}
	defer rows.Close()
	for rows.Next() {
	}
	if rErr := rows.Err(); rErr != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(rErr) {
			return model.DBDiagCapUnknown, "", rErr
		}
		if isPGPermissionDenied(rErr) {
			return model.DBDiagCapDenied, "permission denied querying pg_stat_statements", nil
		}
		if isPGPrerequisiteState(rErr) {
			return model.DBDiagCapDisabled, "pg_stat_statements must be loaded via shared_preload_libraries", nil
		}
		return model.DBDiagCapUnknown, "", nil
	}
	return model.DBDiagCapAvailable, "", nil
}

func lookupPGStatStatementsSchema(ctx context.Context, conn *pgx.Conn) (string, bool, error) {
	var schema string
	err := conn.QueryRow(ctx, `
		SELECT n.nspname
		FROM pg_catalog.pg_extension e
		JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'pg_stat_statements'
		LIMIT 1
	`).Scan(&schema)
	if err != nil {
		if err == pgx.ErrNoRows {
			return "", false, nil
		}
		return "", false, err
	}
	return schema, true, nil
}

func probePGQueryCap(ctx context.Context, conn *pgx.Conn, query string) (string, error) {
	rows, err := conn.Query(ctx, query)
	if err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return model.DBDiagCapUnknown, err
		}
		if isPGPermissionDenied(err) {
			return model.DBDiagCapDenied, nil
		}
		if isPGPrerequisiteState(err) {
			return model.DBDiagCapDisabled, nil
		}
		if isPGUndefinedObject(err) {
			return model.DBDiagCapUnsupported, nil
		}
		return model.DBDiagCapUnknown, nil
	}
	defer rows.Close()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil || isPGTransportOrTimeoutError(err) {
			return model.DBDiagCapUnknown, err
		}
		if isPGPermissionDenied(err) {
			return model.DBDiagCapDenied, nil
		}
		return model.DBDiagCapUnknown, nil
	}
	return model.DBDiagCapAvailable, nil
}
