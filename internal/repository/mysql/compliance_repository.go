package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const complianceEvidencePackExportedEvent = "compliance.evidence_pack_exported"

// ComplianceRepository implements real-MySQL SOC2/ISO27001 posture fact
// queries, redacted evidence extraction, and atomic ledger+audit writes.
type ComplianceRepository struct {
	db *sql.DB
}

// NewComplianceRepository constructs a MySQL-backed ComplianceRepository.
func NewComplianceRepository(db *sql.DB) *ComplianceRepository {
	return &ComplianceRepository{db: db}
}

// CollectPostureFacts gathers factual operational counts across all 10 SOC2 /
// ISO27001 controls from live MySQL tables without touching secret columns or
// private incident_postmortem_drafts (ADR-1 / C-W1-P0-7).
func (r *ComplianceRepository) CollectPostureFacts(
	ctx context.Context,
	windowFrom, windowTo time.Time,
	envelopeVersion, primaryKeyID string,
) (service.CompliancePostureFacts, error) {
	var f service.CompliancePostureFacts
	fromUTC := windowFrom.UTC()
	toUTC := windowTo.UTC()

	// 1. Security policy & MFA enrollment
	var reqAdmins, reqProd, reqAll int
	if err := r.db.QueryRowContext(ctx, `
		select require_mfa_for_admins, require_mfa_for_production_access, require_mfa_for_all_users
		from security_policies
		where id = 1
	`).Scan(&reqAdmins, &reqProd, &reqAll); err != nil && err != sql.ErrNoRows {
		return f, fmt.Errorf("compliance query security_policies: %w", err)
	}
	f.RequireMFAForAdmins = reqAdmins != 0
	f.RequireMFAForProductionAccess = reqProd != 0
	f.RequireMFAForAllUsers = reqAll != 0

	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when r.name = 'admin' then 1 else 0 end), 0),
			coalesce(sum(case when r.name = 'editor' then 1 else 0 end), 0),
			coalesce(sum(case when r.name = 'viewer' then 1 else 0 end), 0),
			coalesce(sum(case when u.access_mode = 'global' then 1 else 0 end), 0),
			coalesce(sum(case when u.access_mode = 'scoped' then 1 else 0 end), 0),
			coalesce(sum(case when u.password_hash not like '$argon2id$%' then 1 else 0 end), 0),
			coalesce(sum(case when m.enabled = 1 then 1 else 0 end), 0),
			coalesce(sum(case when r.name = 'admin' and m.enabled = 1 then 1 else 0 end), 0)
		from users u
		join roles r on r.id = u.role_id
		left join user_mfa_totp m on m.user_id = u.id
		where u.is_active = 1
	`).Scan(
		&f.ActiveUsers,
		&f.ActiveAdmins,
		&f.ActiveEditors,
		&f.ActiveViewers,
		&f.GlobalAccessUsers,
		&f.ScopedAccessUsers,
		&f.LegacyPasswordHashUsers,
		&f.EnrolledActiveUsers,
		&f.EnrolledActiveAdmins,
	); err != nil {
		return f, fmt.Errorf("compliance query active user hygiene: %w", err)
	}

	// 3. Teams, team_scopes & machine credentials
	if err := r.db.QueryRowContext(ctx, `
		select
			(select count(*) from teams where archived_at is null),
			(select count(*) from team_scopes)
	`).Scan(&f.ActiveTeams, &f.TeamScopeBindings); err != nil {
		return f, fmt.Errorf("compliance query team scope counts: %w", err)
	}
	soon := toUTC.AddDate(0, 0, 14)
	if err := r.db.QueryRowContext(ctx, `
		select
			coalesce(sum(case when revoked_at is null and expires_at > ? then 1 else 0 end), 0),
			coalesce(sum(case when revoked_at is null and expires_at > ? and expires_at <= ? then 1 else 0 end), 0),
			coalesce(sum(case when revoked_at is null and expires_at is null then 1 else 0 end), 0)
		from machine_principal_credentials
	`, toUTC, toUTC, soon).Scan(
		&f.ActiveMachineCredentials,
		&f.ExpiringMachineCredentials,
		&f.NoExpiryMachineCredentials,
	); err != nil {
		return f, fmt.Errorf("compliance query machine credentials: %w", err)
	}

	// 4. Vault encryption hygiene across ALL 7 secret tables
	vaultTables, err := InspectVaultSecretInventory(ctx, r.db, envelopeVersion, primaryKeyID, false)
	if err != nil {
		return f, fmt.Errorf("compliance inspect vault tables: %w", err)
	}
	f.VaultTables = vaultTables
	if err := r.db.QueryRowContext(ctx, `
		select count(*) from governance_webhooks where url_ciphertext is null or url_ciphertext = ''
	`).Scan(&f.WebhooksMissingURLEncrypted); err != nil {
		return f, fmt.Errorf("compliance query webhook url encryption: %w", err)
	}

	// 5. Governed query access & disclosure
	if err := r.db.QueryRowContext(ctx, `
		select
			(select count(*) from query_target_credentials qtc
			 join resources res on res.id = qtc.resource_id
			 join environments env on env.id = res.environment_id
			 where qtc.enabled = 1 and res.archived_at is null and env.tier = 'production'),
			(select count(*) from query_result_disclosure_policies)
	`).Scan(&f.ProductionQueryTargets, &f.DisclosurePolicyCount); err != nil {
		return f, fmt.Errorf("compliance query production targets and disclosure: %w", err)
	}
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when status = 'approved' then 1 else 0 end), 0),
			coalesce(sum(case when reviewer_user_id is not null and reviewer_user_id = requester_user_id then 1 else 0 end), 0)
		from query_access_requests
		where created_at >= ? and created_at < ?
	`, fromUTC, toUTC).Scan(
		&f.QueryAccessRequestsWindow,
		&f.QueryAccessApprovedWindow,
		&f.QueryAccessSelfApproved,
	); err != nil {
		return f, fmt.Errorf("compliance query access requests: %w", err)
	}

	// 6. Audit durability & latest compliance export
	var oldestAudit, newestAudit sql.NullTime
	if err := r.db.QueryRowContext(ctx, `
		select
			(select count(*) from audit_events where created_at >= ? and created_at < ?),
			min(created_at),
			max(created_at)
		from audit_events
	`, fromUTC, toUTC).Scan(&f.AuditEventsWindow, &oldestAudit, &newestAudit); err != nil {
		return f, fmt.Errorf("compliance query audit durability: %w", err)
	}
	f.OldestAuditEventAt = nullTimeToPtr(oldestAudit)
	f.NewestAuditEventAt = nullTimeToPtr(newestAudit)

	var latestKey string
	var latestAt time.Time
	if err := r.db.QueryRowContext(ctx, `
		select export_key, created_at
		from compliance_evidence_exports
		order by created_at desc, id desc
		limit 1
	`).Scan(&latestKey, &latestAt); err == nil {
		f.LatestExportKey = latestKey
		t := latestAt.UTC()
		f.LatestExportAt = &t
	} else if err != sql.ErrNoRows {
		return f, fmt.Errorf("compliance query latest export: %w", err)
	}

	// 7. Incident response governance (strictly excludes incident_postmortem_drafts)
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when status <> 'resolved' then 1 else 0 end), 0),
			coalesce(sum(case when status = 'resolved' then 1 else 0 end), 0),
			coalesce(sum(case when status = 'resolved' and severity in ('p1','p2') then 1 else 0 end), 0),
			coalesce(sum(case when status = 'resolved' and severity in ('p1','p2') and postmortem_updated_at is not null then 1 else 0 end), 0)
		from incidents
		where triggered_at >= ? and triggered_at < ?
	`, fromUTC, toUTC).Scan(
		&f.IncidentsWindow,
		&f.OpenIncidentsWindow,
		&f.ResolvedIncidentsWindow,
		&f.ResolvedP1P2Window,
		&f.ResolvedP1P2WithPostmortem,
	); err != nil {
		return f, fmt.Errorf("compliance query incidents: %w", err)
	}
	if err := r.db.QueryRowContext(ctx, `
		select
			(select count(*) from oncall_schedules where active = 1),
			(select count(*) from escalation_policies where active = 1)
	`).Scan(&f.ActiveOncallSchedules, &f.ActiveEscalationPolicies); err != nil {
		return f, fmt.Errorf("compliance query oncall and escalation policies: %w", err)
	}

	// 8. Service SLO coverage
	if err := r.db.QueryRowContext(ctx, `
		select
			count(distinct r.id),
			count(distinct case when s.id is not null then r.id end)
		from resources r
		join environments e on e.id = r.environment_id
		left join service_slos s on s.resource_id = r.id and s.is_active = 1
		where r.resource_type = 'service'
		  and r.archived_at is null
		  and e.tier = 'production'
	`).Scan(&f.ActiveProductionServices, &f.CoveredProductionServicesBySLO); err != nil {
		return f, fmt.Errorf("compliance query service slo coverage: %w", err)
	}

	// 9. Change & runbook governance
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when approved_by_user_id is not null then 1 else 0 end), 0),
			coalesce(sum(case when approved_by_user_id is not null and approved_by_user_id = requester_user_id then 1 else 0 end), 0),
			coalesce(sum(case when freeze_override = 1 then 1 else 0 end), 0)
		from change_requests
		where created_at >= ? and created_at < ?
	`, fromUTC, toUTC).Scan(
		&f.ChangesWindow,
		&f.ApprovedChangesWindow,
		&f.SelfApprovedChanges,
		&f.FreezeOverrideChanges,
	); err != nil {
		return f, fmt.Errorf("compliance query change requests: %w", err)
	}
	if err := r.db.QueryRowContext(ctx, `
		select count(*)
		from governance_windows
		where window_kind = 'change_freeze'
		  and cancelled_at is null
		  and starts_at <= ?
		  and ends_at > ?
	`, toUTC, toUTC).Scan(&f.ActiveChangeFreezeCount); err != nil {
		return f, fmt.Errorf("compliance query active change freezes: %w", err)
	}
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when approved_by_user_id is not null then 1 else 0 end), 0),
			coalesce(sum(case when status = 'unknown' then 1 else 0 end), 0)
		from runbook_executions
		where created_at >= ? and created_at < ?
	`, fromUTC, toUTC).Scan(
		&f.RunbookExecutionsWindow,
		&f.ApprovedRunbooksWindow,
		&f.UnknownRunbookExecutions,
	); err != nil {
		return f, fmt.Errorf("compliance query runbook executions: %w", err)
	}

	// 10. External integration hardening
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when hmac_enabled = 1 then 1 else 0 end), 0)
		from alert_integrations
		where is_active = 1
	`).Scan(&f.ActiveAlertIntegrations, &f.HMACAlertIntegrations); err != nil {
		return f, fmt.Errorf("compliance query alert integrations: %w", err)
	}
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when expected_tenant_id <> '' then 1 else 0 end), 0)
		from im_callback_configs
		where is_active = 1
	`).Scan(&f.ActiveIMCallbacks, &f.TenantBoundIMCallbacks); err != nil {
		return f, fmt.Errorf("compliance query im callbacks: %w", err)
	}
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when allowed_environment_id is not null then 1 else 0 end), 0),
			coalesce(sum(case when allowed_source_url_prefix is not null and allowed_source_url_prefix <> '' then 1 else 0 end), 0)
		from ci_integrations
		where is_active = 1
	`).Scan(&f.ActiveCIIntegrations, &f.EnvBoundCIIntegrations, &f.PrefixBoundCIIntegrations); err != nil {
		return f, fmt.Errorf("compliance query ci integrations: %w", err)
	}
	if err := r.db.QueryRowContext(ctx, `
		select
			count(*),
			coalesce(sum(case when url_ciphertext is not null and url_ciphertext <> '' then 1 else 0 end), 0)
		from governance_webhooks
		where is_active = 1
	`).Scan(&f.ActiveWebhooks, &f.EncryptedURLWebhooks); err != nil {
		return f, fmt.Errorf("compliance query webhooks hardening: %w", err)
	}

	return f, nil
}

// ListEvidenceExports returns paginated rows from compliance_evidence_exports
// ordered newest-first.
func (r *ComplianceRepository) ListEvidenceExports(
	ctx context.Context,
	page, pageSize int,
) ([]model.ComplianceEvidenceExportRecord, int, error) {
	var total int
	if err := r.db.QueryRowContext(ctx, `select count(*) from compliance_evidence_exports`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count compliance evidence exports: %w", err)
	}
	offset := (page - 1) * pageSize
	rows, err := r.db.QueryContext(ctx, `
		select id, export_key, exported_by_user_id, window_from, window_to,
		       artifacts_json, max_rows_per_artifact, total_rows, truncated,
		       archive_bytes, manifest_sha256, archive_sha256, created_at
		from compliance_evidence_exports
		order by created_at desc, id desc
		limit ? offset ?
	`, pageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list compliance evidence exports: %w", err)
	}
	defer rows.Close()

	items := make([]model.ComplianceEvidenceExportRecord, 0)
	for rows.Next() {
		var rec model.ComplianceEvidenceExportRecord
		var artifactsRaw []byte
		var truncatedInt int
		if err := rows.Scan(
			&rec.ID,
			&rec.ExportKey,
			&rec.ExportedByUserID,
			&rec.WindowFrom,
			&rec.WindowTo,
			&artifactsRaw,
			&rec.MaxRowsPerArtifact,
			&rec.TotalRows,
			&truncatedInt,
			&rec.ArchiveBytes,
			&rec.ManifestSHA256,
			&rec.ArchiveSHA256,
			&rec.CreatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("scan compliance evidence export: %w", err)
		}
		if err := json.Unmarshal(artifactsRaw, &rec.Artifacts); err != nil {
			return nil, 0, fmt.Errorf("decode compliance evidence export artifacts: %w", err)
		}
		if rec.Artifacts == nil {
			rec.Artifacts = []string{}
		}
		rec.Truncated = truncatedInt != 0
		rec.WindowFrom = rec.WindowFrom.UTC()
		rec.WindowTo = rec.WindowTo.UTC()
		rec.CreatedAt = rec.CreatedAt.UTC()
		items = append(items, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate compliance evidence exports: %w", err)
	}
	return items, total, nil
}

// RecordEvidenceExportWithAudit atomically inserts one compliance_evidence_exports
// ledger row and its paired compliance.evidence_pack_exported audit event in a
// single transaction (fail-closed self-audit per ADR-2 / C-W1-P0-8).
func (r *ComplianceRepository) RecordEvidenceExportWithAudit(
	ctx context.Context,
	rec model.ComplianceEvidenceExportRecord,
) (model.ComplianceEvidenceExportRecord, error) {
	artifactsRaw, err := json.Marshal(rec.Artifacts)
	if err != nil {
		return model.ComplianceEvidenceExportRecord{}, fmt.Errorf("marshal compliance export artifacts: %w", err)
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ComplianceEvidenceExportRecord{}, fmt.Errorf("begin compliance evidence export tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	createdAt := rec.CreatedAt.UTC().Truncate(time.Microsecond)
	if createdAt.IsZero() {
		createdAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	res, err := tx.ExecContext(ctx, `
		insert into compliance_evidence_exports (
			export_key, exported_by_user_id, window_from, window_to,
			artifacts_json, max_rows_per_artifact, total_rows, truncated,
			archive_bytes, manifest_sha256, archive_sha256, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rec.ExportKey, rec.ExportedByUserID,
		rec.WindowFrom.UTC().Truncate(time.Microsecond),
		rec.WindowTo.UTC().Truncate(time.Microsecond),
		string(artifactsRaw), rec.MaxRowsPerArtifact, rec.TotalRows,
		boolToTinyInt(rec.Truncated), rec.ArchiveBytes,
		rec.ManifestSHA256, rec.ArchiveSHA256, createdAt)
	if err != nil {
		return model.ComplianceEvidenceExportRecord{}, fmt.Errorf("insert compliance evidence export: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.ComplianceEvidenceExportRecord{}, fmt.Errorf("read compliance evidence export id: %w", err)
	}
	rec.ID = uint64(id64)
	rec.CreatedAt = createdAt

	changes := []model.AuditChange{
		{Field: "compliance.exportKey", Operation: model.AuditChangeAdd, After: rec.ExportKey},
		{Field: "compliance.windowFrom", Operation: model.AuditChangeAdd, After: rec.WindowFrom.UTC().Format(time.RFC3339)},
		{Field: "compliance.windowTo", Operation: model.AuditChangeAdd, After: rec.WindowTo.UTC().Format(time.RFC3339)},
		{Field: "compliance.artifacts", Operation: model.AuditChangeAdd, After: rec.Artifacts},
		{Field: "compliance.totalRows", Operation: model.AuditChangeAdd, After: rec.TotalRows},
		{Field: "compliance.truncated", Operation: model.AuditChangeAdd, After: rec.Truncated},
		{Field: "compliance.archiveBytes", Operation: model.AuditChangeAdd, After: rec.ArchiveBytes},
		{Field: "compliance.archiveSha256", Operation: model.AuditChangeAdd, After: rec.ArchiveSHA256},
		{Field: "compliance.manifestSha256", Operation: model.AuditChangeAdd, After: rec.ManifestSHA256},
	}
	if err := insertOperationalAuditTx(ctx, tx, rec.ExportedByUserID, nil, complianceEvidencePackExportedEvent, changes); err != nil {
		return model.ComplianceEvidenceExportRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ComplianceEvidenceExportRecord{}, fmt.Errorf("commit compliance evidence export tx: %w", err)
	}
	return rec, nil
}

var _ service.ComplianceRepository = (*ComplianceRepository)(nil)
