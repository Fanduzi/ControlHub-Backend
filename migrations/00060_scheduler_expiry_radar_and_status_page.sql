-- +goose Up
-- Phase 2 (v1.6.0): Built-in HA Scheduler, Pure-Go TLS Cert Scanner,
-- Unified Expiry Radar, and Authenticated Internal Status Page (ADR-9 / W1-P0-1).
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

ALTER TABLE resource_probe_configs
    ADD COLUMN target_host VARCHAR(255) NULL
    COMMENT 'Optional admin-governed target hostname or IP literal for CI types without a profile host column (service, database_cluster, control_plane_component)'
    AFTER tls_server_name;

ALTER TABLE machine_principal_credentials
    ADD KEY idx_mpc_revoked_expires (revoked_at, expires_at, id);

ALTER TABLE query_access_requests
    ADD KEY idx_qar_status_expires (status, expires_at, id);

ALTER TABLE incidents
    ADD COLUMN open_internal_group_key VARBINARY(32)
        GENERATED ALWAYS AS (IF(integration_id IS NULL AND status <> 'resolved', group_key_sha256, NULL)) STORED
        COMMENT 'Partial-unique generated key enforcing at most one open non-integrated incident per group_key_sha256'
        AFTER open_group_key,
    ADD UNIQUE KEY uk_incidents_open_internal_group (open_internal_group_key);

CREATE TABLE IF NOT EXISTS ops_scheduled_jobs (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate scheduled job primary key',
    name VARCHAR(128) NOT NULL COMMENT 'Workspace-unique scheduled job display name',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional plain-text job description',
    job_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed job kind allowlist (active_health_probe, tls_cert_scan, expiry_radar_sweep, runbook_dry_run)',
    cron_expr VARCHAR(100) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Standard 5-field POSIX cron expression evaluated in timezone',
    timezone VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'UTC' COMMENT 'Explicit IANA timezone name (Local forbidden)',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether job is eligible for HA scheduler claiming',
    is_global TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 for global workspace jobs (admin-only); 0 for scoped jobs',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized environment scope binding (NULL when unscoped by environment)',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized owner scope binding (NULL when unscoped by owner)',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized owning teams.id binding (NULL when global)',
    config_json JSON NOT NULL COMMENT 'Validated closed-schema per-kind non-secret configuration JSON',
    status ENUM('idle','running') NOT NULL DEFAULT 'idle' COMMENT 'Current HA lease state',
    next_run_at DATETIME(6) NOT NULL COMMENT 'Strictly future UTC next scheduled occurrence',
    claimable_at DATETIME(6) NOT NULL COMMENT 'Single indexed UTC eligibility timestamp for FOR UPDATE SKIP LOCKED claiming (next_run_at when idle, lease_expires_at when running)',
    lease_token CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Random 32-hex fencing token guarding completion writes',
    lease_owner VARCHAR(128) NULL COMMENT 'Replica identifier currently holding the lease',
    lease_expires_at DATETIME(6) NULL COMMENT 'UTC lease expiration timestamp computed strictly from DB NOW(6)',
    pending_trigger_by_user_id BIGINT UNSIGNED NULL COMMENT 'Optional operator users.id when manually triggered; cleared upon HA claim',
    last_run_id BIGINT UNSIGNED NULL COMMENT 'Most recent ops_scheduled_job_runs.id claimed for this job',
    last_run_at DATETIME(6) NULL COMMENT 'UTC timestamp of the most recent completed run',
    last_run_status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Most recent run outcome (succeeded, failed, lease_expired)',
    last_run_duration_ms INT UNSIGNED NULL COMMENT 'Duration in milliseconds of the most recent completed run',
    last_error VARCHAR(500) NULL COMMENT 'Sanitized bounded summary of the most recent failure',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic concurrency version incremented on mutations',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who created this scheduled job',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who last updated this scheduled job',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_sched_jobs_name (name),
    KEY idx_sched_jobs_claim (enabled, status, claimable_at, id),
    KEY idx_sched_jobs_scope (scope_environment_id, scope_owner_id, owning_team_id),
    CONSTRAINT chk_sched_jobs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run')),
    CONSTRAINT chk_sched_jobs_name CHECK (name <> ''),
    CONSTRAINT chk_sched_jobs_cron CHECK (cron_expr <> ''),
    CONSTRAINT fk_sched_jobs_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_sched_jobs_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_sched_jobs_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_sched_jobs_pending_trigger FOREIGN KEY (pending_trigger_by_user_id) REFERENCES users(id) ON DELETE SET NULL,
    CONSTRAINT fk_sched_jobs_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_sched_jobs_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Built-in multi-replica HA scheduled governance and active probing jobs';

CREATE TABLE IF NOT EXISTS ops_scheduled_job_runs (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate scheduled job run primary key',
    job_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent ops_scheduled_jobs.id',
    job_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed job kind snapshot at execution time',
    trigger_source ENUM('schedule','manual') NOT NULL COMMENT 'Whether this run fired on cron schedule or manual operator trigger',
    triggered_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who manually triggered this run; NULL for scheduled ticks',
    replica_id VARCHAR(128) NOT NULL COMMENT 'Replica identifier that claimed and executed this run',
    status ENUM('running','succeeded','failed','lease_expired') NOT NULL COMMENT 'Lifecycle state of this execution run',
    started_at DATETIME(6) NOT NULL COMMENT 'UTC execution start timestamp from DB NOW(6)',
    completed_at DATETIME(6) NULL COMMENT 'UTC execution completion timestamp from DB NOW(6)',
    duration_ms INT UNSIGNED NULL COMMENT 'Elapsed execution duration in milliseconds',
    summary_json JSON NULL COMMENT 'Sanitized counts-only execution summary JSON (zero secrets or emails)',
    error_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Controlled machine-readable error classification',
    error_summary VARCHAR(500) NULL COMMENT 'Sanitized bounded failure summary',
    KEY idx_sched_runs_job_started (job_id, started_at, id),
    KEY idx_sched_runs_started (started_at, id),
    CONSTRAINT chk_sched_runs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run')),
    CONSTRAINT fk_sched_runs_job FOREIGN KEY (job_id) REFERENCES ops_scheduled_jobs(id) ON DELETE CASCADE,
    CONSTRAINT fk_sched_runs_triggered_by FOREIGN KEY (triggered_by_user_id) REFERENCES users(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Bounded execution history of built-in HA scheduled jobs (pruned after 30 days)';

CREATE TABLE IF NOT EXISTS resource_tls_certificates (
    resource_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT 'Target resources.id (one latest TLS certificate snapshot per CI)',
    target_host VARCHAR(255) NOT NULL COMMENT 'Resolved hostname or IP scanned via netprobe',
    port INT UNSIGNED NOT NULL COMMENT 'Scanned TCP/TLS port (1..65535)',
    server_name VARCHAR(255) NOT NULL COMMENT 'TLS SNI ServerName used during handshake and x509 verification',
    subject_cn VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'Bounded sanitized leaf certificate Subject CommonName',
    issuer_cn VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'Bounded sanitized leaf certificate Issuer CommonName',
    serial_hex VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Lowercase hex leaf certificate serial number',
    fingerprint_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Lowercase 64-hex SHA-256 fingerprint of leaf DER bytes',
    tls_version VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'Negotiated TLS protocol version (TLS 1.2 or TLS 1.3)',
    not_before DATETIME(6) NULL COMMENT 'UTC leaf certificate validity start timestamp',
    not_after DATETIME(6) NULL COMMENT 'UTC leaf certificate expiration timestamp (days remaining computed dynamically)',
    chain_verified TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when explicit x509.Verify succeeded against configured roots and SNI',
    scan_status ENUM('ok','error') NOT NULL COMMENT 'Whether the latest TLS handshake captured leaf metadata cleanly',
    last_error VARCHAR(255) NULL COMMENT 'Controlled verificationError or sanitized handshake error summary',
    scanned_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp when this certificate snapshot was captured',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC row update timestamp',
    KEY idx_res_tls_certs_not_after (not_after, resource_id),
    KEY idx_res_tls_certs_status (scan_status, scanned_at),
    CONSTRAINT chk_res_tls_certs_port CHECK (port >= 1 AND port <= 65535),
    CONSTRAINT fk_res_tls_certs_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Pure-Go handshake-only TLS certificate metadata snapshots per CMDB resource';

CREATE TABLE IF NOT EXISTS expiry_alert_dispatches (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate expiry alert dispatch ledger primary key',
    item_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Expiring asset kind (tls_cert, machine_credential, query_access_grant)',
    item_id BIGINT UNSIGNED NOT NULL COMMENT 'Stable item identifier (resource_id, credential_id, or query_access_request_id)',
    threshold_bucket VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Urgency threshold bucket alerted (30d, 14d, 7d, 1d, expired, expiring_1h)',
    target_expires_at DATETIME(6) NOT NULL COMMENT 'Exact UTC expires_at / not_after targeted (renewals shift timestamp and re-arm alerts)',
    event_type VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Emitted governance outbox event type (expiry.warning or expiry.critical)',
    linked_incident_id BIGINT UNSIGNED NULL COMMENT 'Optional auto-created or deduplicated production TLS incidents.id',
    dispatched_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp when this threshold alert was durably enqueued',
    UNIQUE KEY uk_expiry_dispatch (item_kind, item_id, threshold_bucket, target_expires_at),
    KEY idx_expiry_dispatch_expires (target_expires_at, id),
    CONSTRAINT chk_expiry_dispatch_kind CHECK (item_kind IN ('tls_cert','machine_credential','query_access_grant')),
    CONSTRAINT chk_expiry_dispatch_bucket CHECK (threshold_bucket IN ('30d','14d','7d','1d','expired','expiring_1h')),
    CONSTRAINT fk_expiry_dispatch_incident FOREIGN KEY (linked_incident_id) REFERENCES incidents(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Idempotent per-threshold expiry radar alert ledger (pruned 180d past target_expires_at)';

CREATE TABLE IF NOT EXISTS status_page_components (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate status page component primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Bound active service CI resources.id (explicit admin opt-in)',
    display_name VARCHAR(120) NOT NULL COMMENT 'Stakeholder-safe component display name',
    component_group VARCHAR(80) NOT NULL DEFAULT 'Core Services' COMMENT 'Stakeholder-safe component grouping label',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional stakeholder-safe plain-text component description',
    display_order INT NOT NULL DEFAULT 0 COMMENT 'Explicit ordering weight on the authenticated company status page',
    is_published TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when visible on GET /status/overview; 0 when unpublished draft',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Administrator users.id who curated this component',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Administrator users.id who last updated this component',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_status_comp_resource (resource_id),
    KEY idx_status_comp_pub_order (is_published, display_order, id),
    CONSTRAINT chk_status_comp_name CHECK (display_name <> ''),
    CONSTRAINT fk_status_comp_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_status_comp_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_status_comp_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Admin-curated opt-in service components displayed on the authenticated internal status page';

CREATE TABLE IF NOT EXISTS incident_status_updates (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate curated incident status update primary key',
    incident_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent incidents.id',
    status_phase ENUM('investigating','identified','monitoring','resolved') NOT NULL COMMENT 'Curated stakeholder communication phase',
    impact_level ENUM('none','minor','major','critical') NOT NULL DEFAULT 'minor' COMMENT 'Curated stakeholder impact severity',
    headline VARCHAR(160) NOT NULL COMMENT 'Stakeholder-safe plain-text incident headline (never raw internal alert titles)',
    message VARCHAR(2000) NOT NULL COMMENT 'Stakeholder-safe plain-text incident update message',
    is_published TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when published to /status/overview; 0 when drafted or retracted',
    author_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who authored this update',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who last edited or retracted this update',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    KEY idx_inc_status_upd_inc (incident_id, created_at, id),
    KEY idx_inc_status_upd_pub (is_published, created_at, id),
    CONSTRAINT chk_inc_status_upd_headline CHECK (headline <> ''),
    CONSTRAINT fk_inc_status_upd_incident FOREIGN KEY (incident_id) REFERENCES incidents(id) ON DELETE RESTRICT,
    CONSTRAINT fk_inc_status_upd_author FOREIGN KEY (author_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_inc_status_upd_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Human-curated stakeholder status page updates decoupled from internal incident alerts and postmortems';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v160_phase2_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v160_phase2_down()
BEGIN
    IF EXISTS (SELECT 1 FROM incident_status_updates LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop incident_status_updates while stakeholder status updates exist';
    END IF;
    IF EXISTS (SELECT 1 FROM status_page_components LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop status_page_components while status page components exist';
    END IF;
    IF EXISTS (SELECT 1 FROM expiry_alert_dispatches LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop expiry_alert_dispatches while expiry alert ledger rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM resource_tls_certificates LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop resource_tls_certificates while TLS certificate snapshots exist';
    END IF;
    IF EXISTS (SELECT 1 FROM ops_scheduled_job_runs LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop ops_scheduled_job_runs while scheduled job run history exists';
    END IF;
    IF EXISTS (SELECT 1 FROM ops_scheduled_jobs LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop ops_scheduled_jobs while scheduled jobs exist';
    END IF;
    IF EXISTS (SELECT 1 FROM resource_probe_configs WHERE target_host IS NOT NULL LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop resource_probe_configs.target_host while target_host values exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v160_phase2_down();
DROP PROCEDURE guard_v160_phase2_down;

DROP TABLE IF EXISTS incident_status_updates;
DROP TABLE IF EXISTS status_page_components;
DROP TABLE IF EXISTS expiry_alert_dispatches;
DROP TABLE IF EXISTS resource_tls_certificates;
DROP TABLE IF EXISTS ops_scheduled_job_runs;
DROP TABLE IF EXISTS ops_scheduled_jobs;

ALTER TABLE incidents
    DROP INDEX uk_incidents_open_internal_group,
    DROP COLUMN open_internal_group_key;

ALTER TABLE query_access_requests
    DROP INDEX idx_qar_status_expires;

ALTER TABLE machine_principal_credentials
    DROP INDEX idx_mpc_revoked_expires;

ALTER TABLE resource_probe_configs
    DROP COLUMN target_host;
