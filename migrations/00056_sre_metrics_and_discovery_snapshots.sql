-- +goose Up
-- Time-leading composite indexes for bounded 7d/30d/90d scoped Company SRE Dashboard queries ([W2-P0-6]).
ALTER TABLE incidents
    ADD KEY idx_incidents_triggered_scope (triggered_at, scope_environment_id, scope_owner_id, owning_team_id, status, severity);

ALTER TABLE service_deployments
    ADD KEY idx_service_deployments_deployed_env (deployed_at, environment_id, service_resource_id);

ALTER TABLE change_requests
    ADD KEY idx_change_requests_completed_scope (completed_at, scope_environment_id, scope_owner_id, owning_team_id, status);

ALTER TABLE runbook_executions
    ADD KEY idx_runbook_executions_created_scope (created_at, scope_environment_id, scope_owner_id, owning_team_id, status);

-- Durable audit projection of confirmed ingestion & auto-discovery collector runs (GET /ops/discovery-runs).
-- Principal/actor/environment identity integrity remains application-owned (matching
-- 00027_collector_scan_lifecycle.sql and audit_events) so deleting users, principals,
-- or environments never blocks writes and historical discovery audit rows stay intact.
CREATE TABLE IF NOT EXISTS discovery_runs (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate discovery run projection primary key',
    batch_scan_id VARCHAR(255) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Collector scan ID or manual ingestion batch reference',
    source VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Discovery source kind: k8s, host, collector, or manual',
    machine_principal_id BIGINT UNSIGNED NULL COMMENT 'Authenticating collector machine_principals.id; NULL for manual admin ingestion',
    actor_user_id BIGINT UNSIGNED NULL COMMENT 'Authenticating operator users.id for manual admin ingestion; NULL for collector scans',
    environment_id BIGINT UNSIGNED NULL COMMENT 'Uniform target environments.id touched by this run; NULL for empty or multi-environment batches',
    collector_scan_result VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Terminal collector scan result (complete, incomplete, failed); NULL for manual ingestion',
    status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Discovery run outcome summary (completed, partial, failed)',
    discovered_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Total rows submitted in this confirmed discovery run',
    created_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Number of new CMDB resources created by this run',
    updated_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Number of existing CMDB resources modified by this run',
    omitted_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Number of previously tracked CIs omitted on a complete scan',
    skipped_count INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Number of matched CMDB resources with no effective changes',
    started_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp when discovery confirmation started',
    completed_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp when discovery confirmation committed',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC row creation timestamp',
    KEY idx_discovery_runs_completed (completed_at, id),
    KEY idx_discovery_runs_env_completed (environment_id, completed_at, id),
    KEY idx_discovery_runs_principal_completed (machine_principal_id, completed_at, id),
    KEY idx_discovery_runs_source_completed (source, completed_at, id),
    CONSTRAINT chk_discovery_runs_scan_id CHECK (batch_scan_id <> ''),
    CONSTRAINT chk_discovery_runs_source CHECK (source IN ('k8s', 'host', 'collector', 'manual')),
    CONSTRAINT chk_discovery_runs_result CHECK (collector_scan_result IS NULL OR collector_scan_result IN ('complete', 'incomplete', 'failed')),
    CONSTRAINT chk_discovery_runs_status CHECK (status IN ('completed', 'partial', 'failed'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Read-only audit projection of confirmed infrastructure auto-discovery and ingestion runs';

CREATE TABLE IF NOT EXISTS discovery_run_resources (
    discovery_run_id BIGINT UNSIGNED NOT NULL COMMENT 'Parent discovery_runs.id',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'CMDB resources.id created, updated, or observed by this discovery run',
    PRIMARY KEY (discovery_run_id, resource_id),
    KEY idx_discovery_run_res_resource (resource_id, discovery_run_id),
    CONSTRAINT fk_drr_run FOREIGN KEY (discovery_run_id) REFERENCES discovery_runs(id) ON DELETE CASCADE,
    CONSTRAINT fk_drr_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Resource membership index for live AccessScope filtering of GET /ops/discovery-runs';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v130_wave2_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v130_wave2_down()
BEGIN
    IF EXISTS (SELECT 1 FROM discovery_runs LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop discovery_runs while discovery audit history rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v130_wave2_down();
DROP PROCEDURE guard_v130_wave2_down;

DROP TABLE IF EXISTS discovery_run_resources;
DROP TABLE IF EXISTS discovery_runs;

ALTER TABLE runbook_executions
    DROP INDEX idx_runbook_executions_created_scope;

ALTER TABLE change_requests
    DROP INDEX idx_change_requests_completed_scope;

ALTER TABLE service_deployments
    DROP INDEX idx_service_deployments_deployed_env;

ALTER TABLE incidents
    DROP INDEX idx_incidents_triggered_scope;
