package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// OnboardingSummaryRepository computes read-only non-secret aggregate counts
// for GET /admin/onboarding/summary using raw database/sql queries.
type OnboardingSummaryRepository struct {
	db *sql.DB
}

// NewOnboardingSummaryRepository constructs a MySQL-backed OnboardingSummaryRepository.
func NewOnboardingSummaryRepository(db *sql.DB) *OnboardingSummaryRepository {
	return &OnboardingSummaryRepository{db: db}
}

// GetOnboardingAssetSummary returns non-archived CMDB resource totals,
// deterministic origin counts, active database instance count, and enabled
// managed workbook / diagnostic target counts. ReadySQLQueryTargets is
// computed by OnboardingSummaryService from ListEnabledSQLQueryTargetBindings
// using live credential resolution and workbench readiness rules.
func (r *OnboardingSummaryRepository) GetOnboardingAssetSummary(ctx context.Context) (model.OnboardingAssetSummary, error) {
	if r == nil || r.db == nil {
		return model.OnboardingAssetSummary{}, fmt.Errorf("onboarding summary database is unavailable")
	}

	var out model.OnboardingAssetSummary

	// Classify every active resource into exactly one origin bucket so
	// manual + k8s + cloud + host + git + other == totalActiveResources.
	// Uses indexed EXISTS lookups (no fan-out joins) against git_service_catalog,
	// resource_external_identifiers, discovery_run_resources/discovery_runs,
	// and resources.origin.
	if err := r.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) AS total_active,
			COALESCE(SUM(CASE WHEN classified.resource_type = 'database_instance' THEN 1 ELSE 0 END), 0) AS active_db_instances,
			COALESCE(SUM(CASE WHEN classified.origin_bucket = 'manual' THEN 1 ELSE 0 END), 0) AS origin_manual,
			COALESCE(SUM(CASE WHEN classified.origin_bucket = 'k8s' THEN 1 ELSE 0 END), 0) AS origin_k8s,
			COALESCE(SUM(CASE WHEN classified.origin_bucket = 'cloud' THEN 1 ELSE 0 END), 0) AS origin_cloud,
			COALESCE(SUM(CASE WHEN classified.origin_bucket = 'host' THEN 1 ELSE 0 END), 0) AS origin_host,
			COALESCE(SUM(CASE WHEN classified.origin_bucket = 'git' THEN 1 ELSE 0 END), 0) AS origin_git,
			COALESCE(SUM(CASE WHEN classified.origin_bucket = 'other' THEN 1 ELSE 0 END), 0) AS origin_other
		FROM (
			SELECT
				r.id,
				r.resource_type,
				CASE
					WHEN EXISTS (
							SELECT 1 FROM git_service_catalog gsc
							WHERE gsc.resource_id = r.id
						)
						OR EXISTS (
							SELECT 1 FROM resource_external_identifiers rei
							WHERE rei.resource_id = r.id
								AND (rei.external_system = 'controlhub-git' OR rei.external_system LIKE 'git-%')
						) THEN 'git'
					WHEN r.origin = 'manual' THEN 'manual'
					WHEN EXISTS (
							SELECT 1 FROM resource_external_identifiers rei
							WHERE rei.resource_id = r.id
								AND rei.external_system LIKE 'k8s-%'
						)
						OR EXISTS (
							SELECT 1 FROM discovery_run_resources drr
							JOIN discovery_runs dr ON dr.id = drr.discovery_run_id
							WHERE drr.resource_id = r.id AND dr.source = 'k8s'
						) THEN 'k8s'
					WHEN EXISTS (
							SELECT 1 FROM resource_external_identifiers rei
							WHERE rei.resource_id = r.id
								AND (
									rei.external_system LIKE 'aws-%'
									OR rei.external_system LIKE 'aliyun-%'
									OR rei.external_system LIKE 'tencent-%'
									OR rei.external_system LIKE 'cloud-%'
								)
						)
						OR EXISTS (
							SELECT 1 FROM discovery_run_resources drr
							JOIN discovery_runs dr ON dr.id = drr.discovery_run_id
							WHERE drr.resource_id = r.id AND dr.source = 'cloud'
						) THEN 'cloud'
					WHEN EXISTS (
							SELECT 1 FROM resource_external_identifiers rei
							WHERE rei.resource_id = r.id
								AND rei.external_system LIKE 'host-%'
						)
						OR EXISTS (
							SELECT 1 FROM discovery_run_resources drr
							JOIN discovery_runs dr ON dr.id = drr.discovery_run_id
							WHERE drr.resource_id = r.id AND dr.source = 'host'
						) THEN 'host'
					ELSE 'other'
				END AS origin_bucket
			FROM resources r
			WHERE r.archived_at IS NULL
		) classified
	`).Scan(
		&out.TotalActiveResources,
		&out.ActiveDatabaseInstances,
		&out.ByOrigin.Manual,
		&out.ByOrigin.K8s,
		&out.ByOrigin.Cloud,
		&out.ByOrigin.Host,
		&out.ByOrigin.Git,
		&out.ByOrigin.Other,
	); err != nil {
		return model.OnboardingAssetSummary{}, fmt.Errorf("onboarding summary query active resources: %w", err)
	}

	if err := r.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*)
			 FROM workbook_engine_configs wec
			 JOIN resources r ON r.id = wec.resource_id
			 WHERE wec.enabled = 1 AND r.archived_at IS NULL),
			(SELECT COUNT(*)
			 FROM db_diagnostic_targets ddt
			 JOIN resources r ON r.id = ddt.resource_id
			 WHERE ddt.enabled = 1 AND r.archived_at IS NULL)
	`).Scan(
		&out.ManagedWorkbookEngines,
		&out.EnabledDiagnosticTargets,
	); err != nil {
		return model.OnboardingAssetSummary{}, fmt.Errorf("onboarding summary query database target bindings: %w", err)
	}

	return out, nil
}

// ListEnabledSQLQueryTargetBindings returns enabled credential metadata rows
// belonging to active non-archived SQL database_instance targets (MySQL, TiDB,
// and PostgreSQL) paired with their connection/environment context so the
// service can evaluate workbench readiness via QueryCredentialResolver.
func (r *OnboardingSummaryRepository) ListEnabledSQLQueryTargetBindings(ctx context.Context) ([]model.OnboardingSQLTargetBinding, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("onboarding summary database is unavailable")
	}

	const resolvedEngine = "LOWER(COALESCE(NULLIF(p.engine, ''), r.resource_subtype))"
	rows, err := r.db.QueryContext(ctx, `
		SELECT
			r.id,
			r.environment_id,
			r.owner_id,
			r.name,
			r.display_name,
			e.name,
			e.slug,
			e.tier,
			`+resolvedEngine+`,
			p.host,
			p.port,
			qtc.database_name,
			qtc.default_schema,
			qtc.engine,
			qtc.credential_ref,
			qtc.enabled,
			qtc.environment_policy
		FROM query_target_credentials qtc
		JOIN resources r ON r.id = qtc.resource_id
		LEFT JOIN resource_profiles_database_instance p ON p.resource_id = r.id
		LEFT JOIN environments e ON e.id = r.environment_id
		WHERE qtc.enabled = 1
		  AND r.archived_at IS NULL
		  AND r.resource_type = 'database_instance'
		  AND LOWER(qtc.engine) IN ('mysql', 'tidb', 'postgresql')
		  AND `+resolvedEngine+` IN ('mysql', 'tidb', 'postgresql')
		  AND LOWER(qtc.engine) = `+resolvedEngine+`
		ORDER BY r.id ASC, qtc.database_name ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("onboarding summary list enabled sql bindings: %w", err)
	}
	defer rows.Close()

	bindings := make([]model.OnboardingSQLTargetBinding, 0)
	for rows.Next() {
		var (
			resID, envID, ownerID          uint64
			resName, displayName           string
			envName, envSlug, envTier      sql.NullString
			engine                         sql.NullString
			host                           sql.NullString
			port                           sql.NullInt64
			dbName, defaultSchema          string
			credEngine, credRef, envPolicy string
			enabled                        int
		)
		if err := rows.Scan(
			&resID,
			&envID,
			&ownerID,
			&resName,
			&displayName,
			&envName,
			&envSlug,
			&envTier,
			&engine,
			&host,
			&port,
			&dbName,
			&defaultSchema,
			&credEngine,
			&credRef,
			&enabled,
			&envPolicy,
		); err != nil {
			return nil, fmt.Errorf("onboarding summary scan enabled sql binding: %w", err)
		}
		bindings = append(bindings, model.OnboardingSQLTargetBinding{
			Target: model.QueryTarget{
				ResourceID:      resID,
				EnvironmentID:   envID,
				OwnerID:         ownerID,
				EnvironmentSlug: envSlug.String,
				EnvironmentTier: envTier.String,
				ResourceName:    resName,
				DisplayName:     displayName,
				ResourceType:    model.ResourceTypeDatabaseInstance,
				ConnectionContext: model.QueryTargetConnectionContext{
					Environment: envName.String,
					Engine:      engine.String,
					Host:        host.String,
					Port:        int(port.Int64),
				},
			},
			Credential: model.QueryCredentialMetadata{
				ResourceID:        resID,
				DatabaseName:      dbName,
				DefaultSchema:     defaultSchema,
				Engine:            credEngine,
				CredentialRef:     credRef,
				Enabled:           enabled != 0,
				EnvironmentPolicy: model.QueryEnvironmentPolicy(envPolicy),
			},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("onboarding summary iterate enabled sql bindings: %w", err)
	}
	return bindings, nil
}

// GetOnboardingIntegrationSummary returns aggregate active counts across alert
// integrations, IM callbacks, outbound webhooks, pull-mode DDL runners,
// machine principals holding at least one unexpired non-revoked credential,
// and enabled HA scheduled jobs.
func (r *OnboardingSummaryRepository) GetOnboardingIntegrationSummary(ctx context.Context, nowUTC time.Time) (model.OnboardingIntegrationSummary, error) {
	if r == nil || r.db == nil {
		return model.OnboardingIntegrationSummary{}, fmt.Errorf("onboarding summary database is unavailable")
	}

	var out model.OnboardingIntegrationSummary
	if err := r.db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM alert_integrations WHERE is_active = 1),
			(SELECT COUNT(*) FROM im_callback_configs WHERE is_active = 1),
			(SELECT COUNT(*) FROM governance_webhooks WHERE is_active = 1),
			(SELECT COUNT(*) FROM db_ddl_runners WHERE status = 'active'),
			(SELECT COUNT(DISTINCT mp.id)
			 FROM machine_principals mp
			 JOIN machine_principal_credentials mpc ON mpc.machine_principal_id = mp.id
			 LEFT JOIN users u ON u.id = mp.owner_user_id
			 WHERE mpc.revoked_at IS NULL
			   AND mpc.expires_at > ?
			   AND (
			     mp.owner_user_id IS NULL
			     OR (
			       u.id IS NOT NULL
			       AND u.is_active = 1
			       AND mp.owner_authorization_version IS NOT NULL
			       AND mp.owner_authorization_version = u.authorization_version
			     )
			   )),
			(SELECT COUNT(*) FROM ops_scheduled_jobs WHERE enabled = 1)
	`, nowUTC.UTC()).Scan(
		&out.ActiveAlertIntegrations,
		&out.ActiveIMCallbacks,
		&out.ActiveWebhooks,
		&out.ActiveDDLRunners,
		&out.ActiveMachinePrincipals,
		&out.ActiveSchedules,
	); err != nil {
		return model.OnboardingIntegrationSummary{}, fmt.Errorf("onboarding summary query integrations: %w", err)
	}

	return out, nil
}
