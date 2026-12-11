-- +goose Up
ALTER TABLE ops_event_outbox
    ADD COLUMN aggregate_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'incident'
    COMMENT 'Owning aggregate domain type (incident, change_request, runbook_execution) isolating per-aggregate FIFO claim ordering'
    AFTER event_type,
    ADD KEY idx_ops_outbox_agg_type (aggregate_type, aggregate_id, status, id);

ALTER TABLE alerts
    DROP INDEX uk_alerts_integration_suppressed,
    DROP COLUMN suppressed_key,
    ADD COLUMN suppressed_key VARBINARY(41) AS (
        IF(
            status = 'suppressed' AND suppressed_by_id IS NOT NULL,
            CONCAT(
                IF(suppression_kind = 'maintenance_window', UNHEX('02'), UNHEX('01')),
                fingerprint_sha256,
                UNHEX(LPAD(HEX(suppressed_by_id), 16, '0'))
            ),
            NULL
        )
    ) STORED COMMENT 'Partial-unique generated key prefixed with 1-byte suppression kind (0x01 silence, 0x02 maintenance_window) preventing ID collisions'
    AFTER active_key,
    ADD UNIQUE KEY uk_alerts_integration_suppressed (integration_id, suppressed_key);

CREATE TABLE IF NOT EXISTS oncall_schedule_spec_versions (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate versioned on-call rotation spec primary key',
    schedule_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent oncall_schedules.id',
    timezone VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'IANA timezone name evaluated in civil time for this version window',
    rotation_start_date DATE NOT NULL COMMENT 'Local civil calendar start date (YYYY-MM-DD) for shift index 0',
    handoff_time CHAR(5) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Local civil handoff time (HH:MM) in schedule timezone',
    shift_length_days INT UNSIGNED NOT NULL COMMENT 'Day-based shift length (1..365)',
    effective_from DATETIME(6) NOT NULL COMMENT 'Inclusive UTC instant when this rotation spec version takes effect',
    effective_to DATETIME(6) NULL COMMENT 'Exclusive UTC instant when superseded by a newer spec version; NULL if open-ended',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    KEY idx_oncall_spec_window (schedule_id, effective_from, effective_to),
    CONSTRAINT chk_oncall_spec_shift_days CHECK (shift_length_days >= 1 AND shift_length_days <= 365),
    CONSTRAINT chk_oncall_spec_range CHECK (effective_to IS NULL OR effective_to > effective_from),
    CONSTRAINT fk_oncall_spec_schedule FOREIGN KEY (schedule_id) REFERENCES oncall_schedules(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Versioned on-call civil-time schedule specs preserving exact historical timelines across edits';

INSERT INTO oncall_schedule_spec_versions (
    schedule_id, timezone, rotation_start_date, handoff_time, shift_length_days, effective_from, effective_to, created_at
)
SELECT s.id, s.timezone, s.rotation_start_date, s.handoff_time, s.shift_length_days, '1970-01-01 00:00:00.000000', NULL, s.created_at
FROM oncall_schedules s
WHERE NOT EXISTS (
    SELECT 1 FROM oncall_schedule_spec_versions v WHERE v.schedule_id = s.id
);

CREATE TABLE IF NOT EXISTS governance_windows (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate governance window primary key',
    window_kind ENUM('maintenance_window','change_freeze') NOT NULL COMMENT 'Governance window kind: maintenance_window (optional alert suppression) or change_freeze (blocks changes/runbooks, never suppresses alerts)',
    name VARCHAR(128) NOT NULL COMMENT 'Human-readable governance window title',
    reason VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Operational justification for this window',
    suppress_alerts TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'When 1 on maintenance_window, suppresses alert paging; strictly 0 for change_freeze',
    block_changes TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'When 1, blocks change starts and mutating runbook executions; strictly 1 for change_freeze',
    allow_emergency_override TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'When 1, permits audited per-change/per-execution admin emergency freeze overrides',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional environments.id scope bound (NULL denotes global/all environments)',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Optional owners.id scope bound',
    team_id BIGINT UNSIGNED NULL COMMENT 'Optional owning teams.id scope bound',
    resource_id BIGINT UNSIGNED NULL COMMENT 'Optional CMDB resources.id scope bound',
    starts_at DATETIME(6) NOT NULL COMMENT 'UTC inclusive half-open window start',
    ends_at DATETIME(6) NOT NULL COMMENT 'UTC exclusive half-open window end',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id that created this window',
    cancelled_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id that cancelled this window early',
    cancelled_at DATETIME(6) NULL COMMENT 'UTC timestamp when cancelled early; NULL while active/scheduled/expired normally',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    KEY idx_gov_win_active (window_kind, cancelled_at, starts_at, ends_at),
    KEY idx_gov_win_scope (scope_environment_id, scope_owner_id, team_id),
    KEY idx_gov_win_resource (resource_id),
    CONSTRAINT chk_gov_win_range CHECK (ends_at > starts_at),
    CONSTRAINT chk_gov_win_freeze_no_suppress CHECK (window_kind <> 'change_freeze' OR suppress_alerts = 0),
    CONSTRAINT chk_gov_win_freeze_blocks CHECK (window_kind <> 'change_freeze' OR block_changes = 1),
    CONSTRAINT fk_gov_win_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gov_win_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gov_win_team FOREIGN KEY (team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gov_win_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE SET NULL,
    CONSTRAINT fk_gov_win_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_gov_win_cancelled_by FOREIGN KEY (cancelled_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Scoped half-open maintenance windows and change freeze policies strictly separated from alert_silences';

CREATE TABLE IF NOT EXISTS change_requests (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate change request primary key',
    change_key VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stable human-readable identifier (e.g. CHG-000001)',
    title VARCHAR(240) NOT NULL COMMENT 'Bounded change request headline',
    description TEXT NOT NULL COMMENT 'Detailed operational change description',
    change_type ENUM('deployment','config','database_ddl','infrastructure','runbook','other') NOT NULL COMMENT 'Closed operational change category',
    risk_level ENUM('low','medium','high','critical') NOT NULL COMMENT 'Change risk tier governing approval authority',
    status ENUM('draft','pending_approval','approved','executing','completed','failed','rolled_back','rejected','cancelled') NOT NULL DEFAULT 'draft' COMMENT 'Change governance lifecycle status',
    resource_id BIGINT UNSIGNED NULL COMMENT 'Optional target CMDB resources.id',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized environments.id scope snapshot',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized owners.id scope snapshot',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Optional owning teams.id scope bound',
    planned_start_at DATETIME(6) NULL COMMENT 'Optional planned UTC execution start time',
    planned_end_at DATETIME(6) NULL COMMENT 'Optional planned UTC execution end time',
    rollback_plan TEXT NULL COMMENT 'Optional rollback procedure description',
    spec_sha256 BINARY(32) NOT NULL COMMENT 'Server-computed SHA-256 of canonical change spec fields verified at approval and start against TOCTOU',
    requester_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who authored this change request',
    approved_by_user_id BIGINT UNSIGNED NULL COMMENT 'Approver users.id (strictly distinct from requester_user_id)',
    approved_at DATETIME(6) NULL COMMENT 'UTC timestamp of approval',
    approval_expires_at DATETIME(6) NULL COMMENT 'UTC expiration of approval window (at most 7 days)',
    rejected_by_user_id BIGINT UNSIGNED NULL COMMENT 'Reviewer users.id who rejected this change request',
    rejection_reason VARCHAR(500) NULL COMMENT 'Optional reviewer rejection justification',
    freeze_override TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when started via an audited per-change admin emergency freeze override',
    freeze_override_window_id BIGINT UNSIGNED NULL COMMENT 'Blocking governance_windows.id overridden at start time',
    freeze_override_by_user_id BIGINT UNSIGNED NULL COMMENT 'Admin users.id who authorized emergency freeze override (distinct from requester)',
    freeze_override_reason VARCHAR(500) NULL COMMENT 'Mandatory 10..500 char justification for emergency freeze override',
    freeze_override_at DATETIME(6) NULL COMMENT 'UTC timestamp when emergency freeze override was recorded',
    linked_incident_id BIGINT UNSIGNED NULL COMMENT 'Optional linked incidents.id',
    started_at DATETIME(6) NULL COMMENT 'UTC timestamp when execution started',
    completed_at DATETIME(6) NULL COMMENT 'UTC timestamp when execution reached completed, failed, or rolled_back',
    outcome_summary VARCHAR(1000) NULL COMMENT 'Bounded post-execution outcome summary',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic state version',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_change_requests_key (change_key),
    KEY idx_change_requests_scope_status (scope_environment_id, scope_owner_id, owning_team_id, status, id),
    KEY idx_change_requests_created_scope (created_at, status, scope_environment_id, scope_owner_id, owning_team_id),
    KEY idx_change_requests_completed (completed_at, status),
    KEY idx_change_requests_resource (resource_id),
    KEY idx_change_requests_incident (linked_incident_id),
    CONSTRAINT chk_cr_no_self_approval CHECK (approved_by_user_id IS NULL OR approved_by_user_id <> requester_user_id),
    CONSTRAINT chk_cr_no_self_freeze_override CHECK (freeze_override_by_user_id IS NULL OR freeze_override_by_user_id <> requester_user_id),
    CONSTRAINT chk_cr_planned_range CHECK (planned_start_at IS NULL OR planned_end_at IS NULL OR planned_end_at > planned_start_at),
    CONSTRAINT fk_cr_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE SET NULL,
    CONSTRAINT fk_cr_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_requester FOREIGN KEY (requester_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_approved_by FOREIGN KEY (approved_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_rejected_by FOREIGN KEY (rejected_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_freeze_window FOREIGN KEY (freeze_override_window_id) REFERENCES governance_windows(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_freeze_by FOREIGN KEY (freeze_override_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_cr_incident FOREIGN KEY (linked_incident_id) REFERENCES incidents(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Governed change requests with two-person approval, anti-TOCTOU spec hash, and change-freeze enforcement';

CREATE TABLE IF NOT EXISTS runbook_targets (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate runbook target primary key',
    name VARCHAR(128) NOT NULL COMMENT 'Unique administrative display name for this runbook execution target',
    target_type ENUM('webhook','k8s_api','ci_pipeline') NOT NULL COMMENT 'Closed safe target adapter type (strict zero raw SSH / arbitrary shell)',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Operational description of the target endpoint',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional environments.id binding for this target; NULL is treated fail-closed as production-impacting',
    config_json JSON NOT NULL COMMENT 'Validated non-secret target endpoint configuration (URLs, CA PEM, namespace/workflow allowlists)',
    secret_ref CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Immutable random 32-hex reference used as Vault GCM AAD suffix runbook-target-auth:<secret_ref>',
    secret_ciphertext TEXT NULL COMMENT 'AAD-bound AES-256-GCM encrypted target credential (bearer/HMAC/CI token); never exposed via API',
    secret_key_id VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Vault encryption key identifier that sealed secret_ciphertext',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether runbooks may execute against this target',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic target version incremented on every config/secret mutation to prevent approval-to-execution TOCTOU',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Admin users.id who created this target',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Admin users.id who last updated this target',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_runbook_targets_name (name),
    UNIQUE KEY uk_runbook_targets_secret_ref (secret_ref),
    KEY idx_runbook_targets_type_enabled (target_type, enabled),
    KEY idx_runbook_targets_scope_env (scope_environment_id),
    CONSTRAINT fk_runbook_targets_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_runbook_targets_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_runbook_targets_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Admin-governed safe runbook execution targets (webhook, k8s_api, ci_pipeline; zero raw SSH)';

CREATE TABLE IF NOT EXISTS runbooks (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate governed runbook/SOP primary key',
    slug VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stable URL-safe runbook slug',
    name VARCHAR(128) NOT NULL COMMENT 'Human-readable runbook title',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Operational summary of when and how to run this runbook',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Optional owning teams.id scope bound',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Optional environments.id scope bound',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Optional owners.id scope bound',
    is_global TINYINT(1) NOT NULL DEFAULT 0 COMMENT 'Admin-explicit flag allowing all scoped operators to read/use this runbook as a global SOP',
    target_id BIGINT UNSIGNED NULL COMMENT 'Optional runbook_targets.id (NULL for sop_only runbooks)',
    action_kind VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed action allowlist: sop_only, webhook_call, k8s_rollout_restart, k8s_scale_deployment, k8s_cordon_node, k8s_uncordon_node, ci_dispatch',
    requires_approval TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether executions require explicit two-person approval before dispatch',
    rule_key VARBINARY(64) NULL COMMENT 'Optional alert rule identity for incident Suggested SOP matching',
    resource_type VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional CMDB resource_type for incident Suggested SOP matching',
    latest_version INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Highest immutable runbook_versions.version created so far',
    published_version INT UNSIGNED NULL COMMENT 'Currently published immutable runbook_versions.version eligible for execution',
    status ENUM('draft','published','archived') NOT NULL DEFAULT 'draft' COMMENT 'Runbook catalog publication lifecycle',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who created this runbook',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who last updated this runbook',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_runbooks_slug (slug),
    KEY idx_runbooks_scope_status (status, is_global, scope_environment_id, scope_owner_id, owning_team_id),
    KEY idx_runbooks_suggest (status, rule_key, resource_type),
    KEY idx_runbooks_target (target_id),
    CONSTRAINT fk_runbooks_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_runbooks_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_runbooks_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_runbooks_target FOREIGN KEY (target_id) REFERENCES runbook_targets(id) ON DELETE RESTRICT,
    CONSTRAINT fk_runbooks_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_runbooks_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Scoped governed operational runbooks and SOPs with strict typed action allowlists';

CREATE TABLE IF NOT EXISTS runbook_versions (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate immutable runbook version primary key',
    runbook_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent runbooks.id',
    version INT UNSIGNED NOT NULL COMMENT 'Monotonic 1-based immutable version number within runbook_id',
    target_id BIGINT UNSIGNED NULL COMMENT 'Snapshot runbook_targets.id bound to this immutable version',
    action_kind VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Snapshot closed action kind bound to this immutable version',
    sop_markdown MEDIUMTEXT NOT NULL COMMENT 'Operator SOP markdown instructions',
    parameters_schema_json JSON NOT NULL COMMENT 'Typed parameter schema array (closed validator formats, max 16 parameters, zero user regex)',
    action_config_json JSON NOT NULL COMMENT 'Typed action template configuration for the bound target adapter',
    spec_sha256 BINARY(32) NOT NULL COMMENT 'Server-computed SHA-256 over immutable version specification fields',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who authored this immutable version',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC version creation timestamp',
    UNIQUE KEY uk_runbook_versions_rb_ver (runbook_id, version),
    KEY idx_runbook_versions_target (target_id),
    CONSTRAINT fk_rbv_runbook FOREIGN KEY (runbook_id) REFERENCES runbooks(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbv_target FOREIGN KEY (target_id) REFERENCES runbook_targets(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbv_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Write-once immutable runbook/SOP version snapshots';

CREATE TABLE IF NOT EXISTS runbook_executions (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate runbook execution primary key',
    execution_key VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Stable human-readable identifier (e.g. RBX-000001)',
    runbook_id BIGINT UNSIGNED NOT NULL COMMENT 'Pinned runbooks.id',
    runbook_version INT UNSIGNED NOT NULL COMMENT 'Pinned immutable runbook_versions.version',
    target_id BIGINT UNSIGNED NULL COMMENT 'Pinned runbook_targets.id at request/approval time',
    target_version BIGINT UNSIGNED NULL COMMENT 'Pinned runbook_targets.version re-verified under FOR UPDATE before dispatch against TOCTOU',
    resource_id BIGINT UNSIGNED NULL COMMENT 'Optional target CMDB resources.id',
    scope_environment_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized environments.id scope snapshot',
    scope_owner_id BIGINT UNSIGNED NULL COMMENT 'Immutable denormalized owners.id scope snapshot',
    owning_team_id BIGINT UNSIGNED NULL COMMENT 'Optional owning teams.id scope bound',
    linked_incident_id BIGINT UNSIGNED NULL COMMENT 'Optional linked incidents.id',
    linked_change_id BIGINT UNSIGNED NULL COMMENT 'Optional linked change_requests.id',
    dry_run TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when execution record represents a dry-run (never dispatches external mutation)',
    params_json JSON NOT NULL COMMENT 'Validated canonical JSON parameter values',
    params_sha256 BINARY(32) NOT NULL COMMENT 'SHA-256 over canonical params_json re-verified before dispatch',
    status ENUM('pending_approval','approved','running','succeeded','failed','rejected','cancelled','unknown') NOT NULL COMMENT 'Two-phase execution lifecycle state (stale running leases resolve to unknown, never auto-retried)',
    requested_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who requested this execution',
    approved_by_user_id BIGINT UNSIGNED NULL COMMENT 'Approver users.id (strictly distinct from requested_by_user_id)',
    approved_at DATETIME(6) NULL COMMENT 'UTC timestamp of approval',
    approval_expires_at DATETIME(6) NULL COMMENT 'UTC expiration of approval window',
    rejected_by_user_id BIGINT UNSIGNED NULL COMMENT 'Reviewer users.id who rejected this execution',
    rejection_reason VARCHAR(500) NULL COMMENT 'Optional rejection justification',
    executed_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who dispatched execution',
    freeze_override TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when executed via an audited per-execution admin emergency freeze override',
    freeze_override_window_id BIGINT UNSIGNED NULL COMMENT 'Blocking governance_windows.id overridden at dispatch time',
    freeze_override_by_user_id BIGINT UNSIGNED NULL COMMENT 'Admin users.id who authorized emergency freeze override (distinct from requester)',
    freeze_override_reason VARCHAR(500) NULL COMMENT 'Mandatory 10..500 char justification for emergency freeze override',
    freeze_override_at DATETIME(6) NULL COMMENT 'UTC timestamp when emergency freeze override was recorded',
    lease_expires_at DATETIME(6) NULL COMMENT 'UTC lease deadline while status=running; expired leases transition to unknown',
    http_status INT NULL COMMENT 'Bounded outbound HTTP response status code',
    output_summary TEXT NULL COMMENT 'Secret-scrubbed, <= 4 KiB UTF-8 redacted execution output summary',
    error_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Controlled failure classification code when status=failed or unknown',
    started_at DATETIME(6) NULL COMMENT 'UTC dispatch start timestamp',
    completed_at DATETIME(6) NULL COMMENT 'UTC terminal completion timestamp',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_runbook_executions_key (execution_key),
    KEY idx_runbook_exec_created_scope (created_at, status, scope_environment_id, scope_owner_id, owning_team_id),
    KEY idx_runbook_exec_rb_status (runbook_id, status, id),
    KEY idx_runbook_exec_lease (status, lease_expires_at),
    KEY idx_runbook_exec_incident (linked_incident_id),
    KEY idx_runbook_exec_change (linked_change_id),
    CONSTRAINT chk_rbx_no_self_approval CHECK (approved_by_user_id IS NULL OR approved_by_user_id <> requested_by_user_id),
    CONSTRAINT chk_rbx_no_self_freeze_override CHECK (freeze_override_by_user_id IS NULL OR freeze_override_by_user_id <> requested_by_user_id),
    CONSTRAINT fk_rbx_runbook_version FOREIGN KEY (runbook_id, runbook_version) REFERENCES runbook_versions(runbook_id, version) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_target FOREIGN KEY (target_id) REFERENCES runbook_targets(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE SET NULL,
    CONSTRAINT fk_rbx_scope_env FOREIGN KEY (scope_environment_id) REFERENCES environments(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_scope_owner FOREIGN KEY (scope_owner_id) REFERENCES owners(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_team FOREIGN KEY (owning_team_id) REFERENCES teams(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_incident FOREIGN KEY (linked_incident_id) REFERENCES incidents(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_change FOREIGN KEY (linked_change_id) REFERENCES change_requests(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_requester FOREIGN KEY (requested_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_approved_by FOREIGN KEY (approved_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_rejected_by FOREIGN KEY (rejected_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_executed_by FOREIGN KEY (executed_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_freeze_window FOREIGN KEY (freeze_override_window_id) REFERENCES governance_windows(id) ON DELETE RESTRICT,
    CONSTRAINT fk_rbx_freeze_by FOREIGN KEY (freeze_override_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Approval-pinned two-phase governed runbook executions with anti-TOCTOU target version locking';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v130_wave1_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v130_wave1_down()
BEGIN
    IF EXISTS (SELECT 1 FROM runbook_executions LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop runbook_executions while execution evidence rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM change_requests LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_requests while change governance rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM runbook_versions LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop runbook_versions while versioned runbook snapshots exist';
    END IF;
    IF EXISTS (SELECT 1 FROM runbooks LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop runbooks while runbook catalog rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM runbook_targets LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop runbook_targets while configured target rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM governance_windows LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop governance_windows while governance window rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM alerts WHERE suppression_kind = 'maintenance_window' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow alerts.suppressed_key while maintenance_window-suppressed alerts exist';
    END IF;
    IF EXISTS (SELECT 1 FROM oncall_schedule_spec_versions WHERE effective_to IS NOT NULL LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop oncall_schedule_spec_versions while historical spec version rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM ops_event_outbox WHERE aggregate_type <> 'incident' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop ops_event_outbox.aggregate_type while non-incident outbox rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v130_wave1_down();
DROP PROCEDURE guard_v130_wave1_down;

DROP TABLE IF EXISTS runbook_executions;
DROP TABLE IF EXISTS runbook_versions;
DROP TABLE IF EXISTS runbooks;
DROP TABLE IF EXISTS runbook_targets;
DROP TABLE IF EXISTS change_requests;
DROP TABLE IF EXISTS governance_windows;
DROP TABLE IF EXISTS oncall_schedule_spec_versions;

ALTER TABLE alerts
    DROP INDEX uk_alerts_integration_suppressed,
    DROP COLUMN suppressed_key,
    ADD COLUMN suppressed_key VARBINARY(40) AS (
        IF(
            status = 'suppressed' AND suppressed_by_id IS NOT NULL,
            CONCAT(fingerprint_sha256, UNHEX(LPAD(HEX(suppressed_by_id), 16, '0'))),
            NULL
        )
    ) STORED COMMENT 'Partial-unique generated key deduplicating repeated suppressed firing alerts under the same active silence window'
    AFTER active_key,
    ADD UNIQUE KEY uk_alerts_integration_suppressed (integration_id, suppressed_key);

ALTER TABLE ops_event_outbox
    DROP INDEX idx_ops_outbox_agg_type,
    DROP COLUMN aggregate_type;
