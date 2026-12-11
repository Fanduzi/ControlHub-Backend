-- +goose Up
-- Widen personal/service machine credential scope cap to support v1.4.0 SRE scopes (ADR-1 / [W1-P0-1]).
ALTER TABLE machine_principal_credentials
    DROP CHECK chk_machine_principal_credentials_scopes,
    ADD CONSTRAINT chk_machine_principal_credentials_scopes CHECK (JSON_TYPE(scopes) = 'ARRAY' AND JSON_LENGTH(scopes) BETWEEN 1 AND 16);

-- Private per-owner incident postmortem drafts editable by the owning operator or
-- their personal BYOA token with postmortem:draft; promotion to incidents.postmortem_*
-- remains exclusively a human operator action (ADR-3 / [W1-P0-5]).
CREATE TABLE IF NOT EXISTS incident_postmortem_drafts (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate postmortem draft primary key',
    incident_id BIGINT UNSIGNED NOT NULL COMMENT 'Target incidents.id for this private postmortem draft',
    owner_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Owning operator users.id; private isolation boundary',
    summary MEDIUMTEXT NOT NULL COMMENT 'Draft executive summary markdown/text',
    root_cause TEXT NOT NULL COMMENT 'Draft root cause analysis',
    action_items TEXT NOT NULL COMMENT 'Draft follow-up action items',
    evidence_json TEXT NULL COMMENT 'Optional sanitized JSON evidence references (max 16 KiB)',
    actor_machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Personal machine_principals.id that last edited this draft; NULL when edited by human session',
    status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'draft' COMMENT 'Draft lifecycle state: draft or promoted',
    promoted_at DATETIME(6) NULL COMMENT 'UTC timestamp when the owning human promoted this draft into incidents.postmortem_*',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC draft creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC draft last update timestamp',
    UNIQUE KEY uk_postmortem_draft_incident_owner (incident_id, owner_user_id),
    KEY idx_postmortem_draft_owner (owner_user_id, updated_at),
    KEY idx_postmortem_draft_machine (actor_machine_principal_id),
    CONSTRAINT fk_postmortem_draft_incident FOREIGN KEY (incident_id) REFERENCES incidents(id) ON DELETE CASCADE,
    CONSTRAINT fk_postmortem_draft_owner FOREIGN KEY (owner_user_id) REFERENCES users(id) ON DELETE CASCADE,
    CONSTRAINT fk_postmortem_draft_machine FOREIGN KEY (actor_machine_principal_id) REFERENCES machine_principals(id) ON DELETE SET NULL,
    CONSTRAINT chk_postmortem_draft_status CHECK (status IN ('draft', 'promoted'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Private per-owner incident postmortem drafts air-gapped from shared incidents.postmortem_*';

-- Replay-safe UTC hourly health probe rollup buckets backing probe_availability
-- Service SLOs and 1h/6h multi-window burn rates (ADR-4 / [W1-P0-7]).
CREATE TABLE IF NOT EXISTS resource_health_probe_buckets (
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Observed CMDB resources.id',
    bucket_start DATETIME(0) NOT NULL COMMENT 'UTC hour floor (YYYY-MM-DD HH:00:00)',
    total_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Total accepted non-replay health observations in this UTC hour',
    healthy_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Count of healthy observations in this UTC hour',
    warning_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Count of warning observations in this UTC hour',
    critical_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Count of critical observations in this UTC hour',
    unknown_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Count of unknown observations in this UTC hour (excluded from availability denominator)',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last update timestamp',
    PRIMARY KEY (resource_id, bucket_start),
    KEY idx_probe_buckets_start (bucket_start),
    CONSTRAINT fk_probe_buckets_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Replay-safe UTC hourly health probe rollup buckets for Service SLO availability and burn-rate calculations';

-- Service-level objectives (SLOs) bound to active service CIs with closed SLI kinds,
-- rolling windows, and exact numeric target bounds preventing divide-by-zero (ADR-5 / [W1-P0-8]).
CREATE TABLE IF NOT EXISTS service_slos (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate service SLO primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target active service CI resources.id',
    name VARCHAR(120) NOT NULL COMMENT 'Human-readable SLO name',
    description VARCHAR(500) NOT NULL DEFAULT '' COMMENT 'Optional bounded SLO description',
    sli_kind VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Closed SLI kind: probe_availability, incident_availability, incident_mttr, or change_failure_rate',
    target_value DECIMAL(10,4) NOT NULL COMMENT 'Exact numeric SLO target: percentage in (0, 100) for ratio SLIs or positive seconds <= 604800 for incident_mttr',
    window_days SMALLINT UNSIGNED NOT NULL COMMENT 'Rolling compliance window in days: 7, 30, or 90',
    severity_filter VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'p1_p2' COMMENT 'Incident severity filter for incident_* SLIs: p1_only, p1_p2, or all',
    burn_rate_fast_threshold DECIMAL(6,2) NOT NULL DEFAULT 14.40 COMMENT 'Fast multi-window burn-rate alert threshold (Google SRE default 14.40)',
    burn_rate_slow_threshold DECIMAL(6,2) NOT NULL DEFAULT 6.00 COMMENT 'Slow multi-window burn-rate alert threshold (Google SRE default 6.00)',
    is_active TINYINT(1) NOT NULL DEFAULT 1 COMMENT 'Whether this SLO is actively evaluated',
    version BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT 'Monotonic configuration version incremented on updates',
    created_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who created this SLO',
    updated_by_user_id BIGINT UNSIGNED NOT NULL COMMENT 'Operator users.id who last updated this SLO',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC creation timestamp',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6) COMMENT 'UTC last modification timestamp',
    UNIQUE KEY uk_service_slos_res_kind_win (resource_id, sli_kind, window_days),
    KEY idx_service_slos_active_res (is_active, resource_id, id),
    CONSTRAINT fk_service_slos_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_service_slos_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT fk_service_slos_updated_by FOREIGN KEY (updated_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    CONSTRAINT chk_service_slos_name CHECK (name <> ''),
    CONSTRAINT chk_service_slos_sli_kind CHECK (sli_kind IN ('probe_availability', 'incident_availability', 'incident_mttr', 'change_failure_rate')),
    CONSTRAINT chk_service_slos_window CHECK (window_days IN (7, 30, 90)),
    CONSTRAINT chk_service_slos_severity CHECK (severity_filter IN ('p1_only', 'p1_p2', 'all')),
    CONSTRAINT chk_service_slos_target CHECK (
        (sli_kind = 'incident_mttr' AND target_value > 0 AND target_value <= 604800)
        OR (sli_kind <> 'incident_mttr' AND target_value > 0 AND target_value < 100)
    ),
    CONSTRAINT chk_service_slos_burn_thresholds CHECK (
        burn_rate_fast_threshold > 0 AND burn_rate_fast_threshold <= 100
        AND burn_rate_slow_threshold > 0 AND burn_rate_slow_threshold <= 100
        AND burn_rate_fast_threshold >= burn_rate_slow_threshold
    )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Service-level objectives (SLOs) bound to active service CIs with exact numeric bounds and error-budget thresholds';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v140_wave1_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v140_wave1_down()
BEGIN
    IF EXISTS (SELECT 1 FROM machine_principal_credentials WHERE JSON_LENGTH(scopes) > 8 LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'machine credentials with >8 scopes must be rotated before rollback';
    END IF;
    IF EXISTS (SELECT 1 FROM incident_postmortem_drafts LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop incident_postmortem_drafts while draft rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM service_slos LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop service_slos while SLO definitions exist';
    END IF;
    IF EXISTS (SELECT 1 FROM resource_health_probe_buckets LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop resource_health_probe_buckets while probe history buckets exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v140_wave1_down();
DROP PROCEDURE guard_v140_wave1_down;

DROP TABLE IF EXISTS service_slos;
DROP TABLE IF EXISTS resource_health_probe_buckets;
DROP TABLE IF EXISTS incident_postmortem_drafts;

ALTER TABLE machine_principal_credentials
    DROP CHECK chk_machine_principal_credentials_scopes,
    ADD CONSTRAINT chk_machine_principal_credentials_scopes CHECK (JSON_TYPE(scopes) = 'ARRAY' AND JSON_LENGTH(scopes) BETWEEN 1 AND 8);
