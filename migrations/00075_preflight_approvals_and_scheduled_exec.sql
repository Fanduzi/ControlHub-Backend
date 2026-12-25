-- +goose Up
-- Phase 3 (v1.23.0 / Issue #437): 3-Second Change Pre-Flight Engine,
-- Configurable Multi-Stage Approval Workflows & Scheduled Maintenance Window Auto-Execution.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS change_preflight_reports (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate change pre-flight report primary key',
    change_request_id BIGINT UNSIGNED NOT NULL COMMENT 'Associated governed change request change_requests.id',
    change_spec_sha256 BINARY(32) NOT NULL COMMENT 'Server-computed change_requests.spec_sha256 snapshot evaluated by this pre-flight run',
    precheck_id BIGINT UNSIGNED NULL COMMENT 'Optional latest change_sql_prechecks.id evaluated during this pre-flight run',
    plan_id BIGINT UNSIGNED NULL COMMENT 'Optional latest change_sql_execution_plans.id evaluated during this pre-flight run',
    target_resource_id BIGINT UNSIGNED NULL COMMENT 'Optional target CMDB resources.id evaluated during this pre-flight run',
    verdict VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Overall fail-honest pre-flight verdict (green, yellow, red, gray)',
    hard_block_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Count of red hard-block checks in checks_json',
    warning_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Count of yellow warning checks in checks_json',
    unknown_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Count of gray unknown or timed-out checks in checks_json',
    duration_ms INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Total wall-clock pre-flight evaluation duration in milliseconds (bounded by 3000ms budget)',
    timed_out TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when one or more concurrent checks hit the 3s evaluation timeout budget',
    checks_json JSON NOT NULL COMMENT 'Ordered 8-check deterministic pre-flight evaluation JSON array (zero PII or raw SQL literals)',
    affected_owners_json JSON NOT NULL COMMENT 'Deduplicated privacy-safe affected service teams and lead display names JSON array (zero emails)',
    notification_draft TEXT NOT NULL COMMENT 'Deterministic privacy-safe plain-text pre-change stakeholder notification draft (zero emails or raw SQL)',
    triggered_by_user_id BIGINT UNSIGNED NULL COMMENT 'Human operator users.id who persisted this pre-flight report; NULL when unset',
    actor_machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Optional personal machine_principals.id when triggered via MCP; NULL for human sessions',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this immutable pre-flight report was persisted',
    KEY idx_cpr_change_created (change_request_id, created_at DESC, id DESC),
    KEY idx_cpr_created_at (created_at),
    CONSTRAINT chk_cpr_verdict CHECK (verdict IN ('green','yellow','red','gray')),
    CONSTRAINT chk_cpr_timed_out CHECK (timed_out IN (0, 1)),
    CONSTRAINT fk_cpr_change FOREIGN KEY (change_request_id) REFERENCES change_requests(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Immutable persisted 3-second change pre-flight evaluation snapshots with 8 deterministic checks and privacy-safe owner notices';

CREATE TABLE IF NOT EXISTS approval_workflow_policies (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate approval workflow policy primary key',
    name VARCHAR(120) NOT NULL COMMENT 'Unique human-readable policy name within ticket_kind',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional operational description of this approval workflow policy',
    ticket_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target governance ticket kind (change_request, data_export, query_access)',
    enabled TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when policy participates in matching on ticket submission; 0 when disabled',
    priority INT UNSIGNED NOT NULL DEFAULT 100 COMMENT 'Ascending match priority (lower value wins first; ties broken by id ASC)',
    environment_tier VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional environment tier match filter (production, staging, development, test; NULL matches all)',
    min_risk_level VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional minimum risk level filter for change_request (low, medium, high, critical; NULL matches all)',
    require_critical_sql TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 to match only change requests whose latest SQL precheck has critical findings',
    require_pii TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 to match only PII-touching tickets (masked data exports or disclosure_reveal query access)',
    change_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional change_type filter for change_request (NULL matches all)',
    auto_approve TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 to safely auto-approve matching non-production low-risk non-PII non-critical tickets with zero stages',
    stages_json JSON NOT NULL COMMENT 'Ordered JSON array of 1..3 serial approval stages (empty array when auto_approve=1)',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic optimistic concurrency version incremented on policy updates',
    created_by_user_id BIGINT UNSIGNED NULL COMMENT 'Global administrator users.id who created this workflow policy',
    updated_by_user_id BIGINT UNSIGNED NULL COMMENT 'Global administrator users.id who last updated this workflow policy',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC policy creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC policy last update timestamp',
    UNIQUE KEY uk_awp_kind_name (ticket_kind, name),
    KEY idx_awp_kind_enabled_prio (ticket_kind, enabled, priority, id),
    CONSTRAINT chk_awp_name CHECK (name <> ''),
    CONSTRAINT chk_awp_ticket_kind CHECK (ticket_kind IN ('change_request','data_export','query_access')),
    CONSTRAINT chk_awp_enabled CHECK (enabled IN (0, 1)),
    CONSTRAINT chk_awp_env_tier CHECK (environment_tier IS NULL OR environment_tier IN ('production','staging','development','test')),
    CONSTRAINT chk_awp_min_risk CHECK (min_risk_level IS NULL OR min_risk_level IN ('low','medium','high','critical')),
    CONSTRAINT chk_awp_req_crit_sql CHECK (require_critical_sql IN (0, 1)),
    CONSTRAINT chk_awp_req_pii CHECK (require_pii IN (0, 1)),
    CONSTRAINT chk_awp_change_type CHECK (change_type IS NULL OR change_type IN ('deployment','config','database_ddl','database_dml','infrastructure','runbook','other')),
    CONSTRAINT chk_awp_auto_approve CHECK (auto_approve IN (0, 1)),
    CONSTRAINT chk_awp_version CHECK (version >= 1),
    CONSTRAINT chk_awp_auto_approve_safe CHECK (
        (auto_approve = 0)
        OR (
            environment_tier IS NOT NULL
            AND environment_tier IN ('staging','development','test')
            AND require_critical_sql = 0
            AND require_pii = 0
            AND (min_risk_level IS NULL OR min_risk_level = 'low')
        )
    )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Admin-governed configurable multi-stage approval workflow and safe non-prod auto-approval policies';

CREATE TABLE IF NOT EXISTS approval_workflow_steps (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate approval workflow step primary key',
    ticket_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Owning governance ticket kind (change_request, data_export, query_access)',
    ticket_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning governance ticket primary key ID within ticket_kind',
    workflow_round INT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic submission round starting at 1 (incremented on withdraw and resubmit)',
    policy_id BIGINT UNSIGNED NULL COMMENT 'Matched approval_workflow_policies.id when materialized; NULL if policy later deleted',
    policy_name VARCHAR(120) NOT NULL DEFAULT '' COMMENT 'Snapshot of matched policy name preserved across policy edits or deletions',
    stage_order TINYINT UNSIGNED NOT NULL COMMENT '1-based serial stage ordinal within workflow_round (1..3)',
    stage_label VARCHAR(120) NOT NULL COMMENT 'Snapshot display label for this approval stage',
    approver_kind VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Required approver authority class (team_lead, team_member, admin)',
    approver_team_id BIGINT UNSIGNED NULL COMMENT 'Optional teams.id whose leads or members may approve this stage; NULL uses ticket owning team',
    allow_admin_fallback TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 when global or in-scope admin may satisfy a team_lead or team_member stage as fallback',
    require_distinct_approver TINYINT(1) NOT NULL DEFAULT 1 COMMENT '1 to block any operator who already approved an earlier stage in this workflow_round',
    status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Step decision state (pending, approved, rejected, skipped)',
    decided_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id who decided this stage; NULL while pending or when auto-approved skipped',
    decided_at DATETIME(6) NULL COMMENT 'UTC timestamp when this stage was decided or skipped',
    decision_note VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Bounded reviewer decision note or auto_approved_by_policy marker',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC row creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC row update timestamp',
    UNIQUE KEY uk_aws_ticket_round_stage (ticket_kind, ticket_id, workflow_round, stage_order),
    KEY idx_aws_ticket_status (ticket_kind, ticket_id, status, stage_order),
    KEY idx_aws_policy_id (policy_id),
    KEY idx_aws_approver_team_status (approver_team_id, status),
    CONSTRAINT chk_aws_ticket_kind CHECK (ticket_kind IN ('change_request','data_export','query_access')),
    CONSTRAINT chk_aws_round CHECK (workflow_round >= 1),
    CONSTRAINT chk_aws_stage_order CHECK (stage_order BETWEEN 1 AND 3),
    CONSTRAINT chk_aws_approver_kind CHECK (approver_kind IN ('team_lead','team_member','admin')),
    CONSTRAINT chk_aws_admin_fallback CHECK (allow_admin_fallback IN (0, 1)),
    CONSTRAINT chk_aws_distinct CHECK (require_distinct_approver IN (0, 1)),
    CONSTRAINT chk_aws_status CHECK (status IN ('pending','approved','rejected','skipped')),
    CONSTRAINT fk_aws_policy FOREIGN KEY (policy_id) REFERENCES approval_workflow_policies(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Materialized per-ticket serial multi-stage approval workflow progress rows preserving immutable round history';

ALTER TABLE change_requests
    ADD COLUMN scheduled_execute_at DATETIME(6) NULL
        COMMENT 'Optional future UTC timestamp when an approved managed_sql change is armed for scheduled auto-execution',
    ADD COLUMN scheduled_window_id BIGINT UNSIGNED NULL
        COMMENT 'Optional bound governance_windows.id maintenance_window covering scheduled_execute_at',
    ADD COLUMN schedule_status VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'none'
        COMMENT 'Scheduled auto-execution state (none, armed, held_freeze, held_lag, held_busy, dispatched, cancelled)',
    ADD COLUMN schedule_status_reason VARCHAR(500) NULL
        COMMENT 'Bounded sanitized explanation when schedule_status is held_* or cancelled',
    ADD COLUMN scheduled_by_user_id BIGINT UNSIGNED NULL
        COMMENT 'Operator users.id who armed scheduled auto-execution (recorded as initiated_by_user_id upon dispatch)',
    ADD COLUMN scheduled_step_up_proof_ref VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NULL
        COMMENT 'Sealed single-use Step-Up TOTP proof reference verified at arming time for production scheduled execution',
    ADD COLUMN scheduled_expected_plan_sha256 CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL
        COMMENT 'Lowercase 64-hex SHA-256 of the approved execution plan pinned when arming scheduled execution',
    ADD COLUMN scheduled_lease_token CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL
        COMMENT 'Short-lived HA worker claim token fencing due scheduled execution dispatch',
    ADD COLUMN scheduled_lease_expires_at DATETIME(6) NULL
        COMMENT 'UTC expiration timestamp of the active HA scheduled execution worker lease',
    ADD KEY idx_cr_scheduled_due (schedule_status, scheduled_execute_at, id),
    ADD KEY idx_cr_scheduled_window (scheduled_window_id),
    ADD CONSTRAINT chk_cr_schedule_status CHECK (schedule_status IN ('none','armed','held_freeze','held_lag','held_busy','dispatched','cancelled')),
    ADD CONSTRAINT fk_cr_scheduled_window FOREIGN KEY (scheduled_window_id) REFERENCES governance_windows(id) ON DELETE SET NULL;

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v123_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v123_down()
BEGIN
    IF EXISTS (SELECT 1 FROM change_preflight_reports LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop change_preflight_reports while pre-flight report rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM approval_workflow_steps LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop approval_workflow_steps while approval workflow step rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM approval_workflow_policies LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop approval_workflow_policies while approval workflow policy rows exist';
    END IF;
    IF EXISTS (
        SELECT 1 FROM change_requests
        WHERE schedule_status <> 'none'
           OR scheduled_execute_at IS NOT NULL
           OR scheduled_window_id IS NOT NULL
           OR schedule_status_reason IS NOT NULL
           OR scheduled_by_user_id IS NOT NULL
           OR scheduled_step_up_proof_ref IS NOT NULL
           OR scheduled_expected_plan_sha256 IS NOT NULL
           OR scheduled_lease_token IS NOT NULL
           OR scheduled_lease_expires_at IS NOT NULL
        LIMIT 1
    ) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop scheduled execution columns from change_requests while scheduled change rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v123_down();
DROP PROCEDURE guard_v123_down;

ALTER TABLE change_requests
    DROP FOREIGN KEY fk_cr_scheduled_window,
    DROP CHECK chk_cr_schedule_status,
    DROP KEY idx_cr_scheduled_window,
    DROP KEY idx_cr_scheduled_due,
    DROP COLUMN scheduled_lease_expires_at,
    DROP COLUMN scheduled_lease_token,
    DROP COLUMN scheduled_expected_plan_sha256,
    DROP COLUMN scheduled_step_up_proof_ref,
    DROP COLUMN scheduled_by_user_id,
    DROP COLUMN schedule_status_reason,
    DROP COLUMN schedule_status,
    DROP COLUMN scheduled_window_id,
    DROP COLUMN scheduled_execute_at;

DROP TABLE IF EXISTS approval_workflow_steps;
DROP TABLE IF EXISTS approval_workflow_policies;
DROP TABLE IF EXISTS change_preflight_reports;
