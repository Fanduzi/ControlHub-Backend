-- +goose Up
-- Phase 1 (v1.21.0 / Issue #435): Alert Auto-Forensics Black Box & Cross-Engine Table Workload Attribution.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

CREATE TABLE IF NOT EXISTS db_table_workload_snapshots (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate table workload snapshot primary key',
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Target binding generation when this snapshot was captured (isolates history across rebinds)',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    captured_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this table workload snapshot was captured',
    interval_sec INT UNSIGNED NULL COMMENT 'Elapsed seconds since previous snapshot in this generation; NULL on baseline or counter reset',
    database_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL DEFAULT '' COMMENT 'Physical database or schema name associated with this table (exact binary collation preserving case)',
    table_name VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin NOT NULL COMMENT 'Physical table name (exact binary collation preserving case)',
    attribution_source VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Attribution source for this row (table_io, digest_ast, hybrid)',
    source_interval_epoch VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Optional source telemetry interval identity (e.g. TiDB SUMMARY_BEGIN_TIME epoch) used to reject cross-interval counter subtraction',
    cum_insert_rows BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative inserted row count at capture time',
    cum_update_rows BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative updated row count at capture time',
    cum_delete_rows BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative deleted row count at capture time',
    cum_select_rows BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative selected or fetched row count at capture time',
    cum_stmt_count BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative statement execution count attributed to this table at capture time',
    cum_latency_ms DECIMAL(18,2) NOT NULL DEFAULT 0.00 COMMENT 'Cumulative execution latency in milliseconds attributed to this table at capture time',
    cum_rows_examined BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Cumulative rows examined or scanned attributed to this table at capture time',
    delta_insert_rows BIGINT UNSIGNED NULL COMMENT 'Non-negative inserted rows delta since previous snapshot; NULL on baseline or counter reset',
    delta_update_rows BIGINT UNSIGNED NULL COMMENT 'Non-negative updated rows delta since previous snapshot; NULL on baseline or counter reset',
    delta_delete_rows BIGINT UNSIGNED NULL COMMENT 'Non-negative deleted rows delta since previous snapshot; NULL on baseline or counter reset',
    delta_select_rows BIGINT UNSIGNED NULL COMMENT 'Non-negative selected rows delta since previous snapshot; NULL on baseline or counter reset',
    delta_stmt_count BIGINT UNSIGNED NULL COMMENT 'Non-negative statement execution count delta since previous snapshot; NULL on baseline, coverage transition, or counter reset',
    delta_latency_ms DECIMAL(18,2) NULL COMMENT 'Non-negative execution latency delta in milliseconds since previous snapshot; NULL on baseline, coverage transition, or counter reset',
    delta_rows_examined BIGINT UNSIGNED NULL COMMENT 'Non-negative rows examined delta since previous snapshot; NULL on baseline, coverage transition, or counter reset',
    op_breakdown_json JSON NULL COMMENT 'Optional per-operation cumulative and non-negative delta breakdown JSON ({cum, delta})',
    top_digests_json JSON NULL COMMENT 'Bounded zero-PII JSON object ({cum, delta}) of sanitized normalized statement digests attributed to this table (max 512 chars each, zero raw literals)',
    dominant_op VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'select' COMMENT 'Dominant observed DML operation for this table in this sample (insert, update, delete, select)',
    counter_reset_detected TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when cumulative counters decreased or source summary interval changed indicating stats reset or server restart',
    KEY idx_db_tws_res_gen_time (resource_id, target_generation, captured_at, id),
    KEY idx_db_tws_res_gen_tbl_time (resource_id, target_generation, database_name, table_name, captured_at, id),
    KEY idx_db_tws_captured (captured_at, id),
    CONSTRAINT chk_db_tws_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_tws_gen CHECK (target_generation >= 1),
    CONSTRAINT chk_db_tws_table CHECK (table_name <> ''),
    CONSTRAINT chk_db_tws_source CHECK (attribution_source IN ('table_io','digest_ast','hybrid')),
    CONSTRAINT chk_db_tws_dom_op CHECK (dominant_op IN ('insert','update','delete','select')),
    CONSTRAINT chk_db_tws_reset CHECK (counter_reset_detected IN (0, 1)),
    CONSTRAINT fk_db_tws_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Time-series zero-PII per-table workload counters, AST-attributed write-target digests, and reset-safe deltas scoped by resource_id and target_generation';

CREATE TABLE IF NOT EXISTS db_table_workload_status (
    resource_id BIGINT UNSIGNED NOT NULL COMMENT 'Target database_instance CI resources.id',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Target binding generation when this collection outcome was recorded',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Target database engine family (mysql, tidb, postgresql)',
    capability_status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Latest observed table workload capability status (available, partial, unavailable, permission_denied, unsupported)',
    capability_reason VARCHAR(256) NULL COMMENT 'Sanitized bounded reason describing degraded, denied, or unavailable workload telemetry',
    last_collected_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp of the latest table workload collection attempt for this target generation',
    last_write_error VARCHAR(256) NULL COMMENT 'Sanitized bounded error summary when snapshot persistence failed; NULL on clean persistence',
    updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC row update timestamp',
    PRIMARY KEY (resource_id, target_generation),
    KEY idx_db_twst_collected (last_collected_at),
    CONSTRAINT chk_db_twst_gen CHECK (target_generation >= 1),
    CONSTRAINT chk_db_twst_engine CHECK (engine IN ('mysql','tidb','postgresql')),
    CONSTRAINT chk_db_twst_cap CHECK (capability_status IN ('available','partial','unavailable','permission_denied','unsupported')),
    CONSTRAINT fk_db_twst_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Latest per-generation table workload collection capability status and persistence error state';

CREATE TABLE IF NOT EXISTS incident_forensics_snapshots (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'Surrogate incident forensics black-box snapshot primary key',
    incident_id BIGINT UNSIGNED NOT NULL COMMENT 'Associated operational incident incidents.id',
    alert_id BIGINT UNSIGNED NULL COMMENT 'Optional triggering alert alerts.id when triggered by inbound alert intake',
    resource_id BIGINT UNSIGNED NULL COMMENT 'Correlated database_instance CI resources.id when resolved at capture time',
    target_generation BIGINT UNSIGNED NULL COMMENT 'Pinned db_diagnostic_targets.target_generation at capture time; NULL when target unconfigured or unavailable',
    engine VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'unknown' COMMENT 'Target database engine family at capture time (mysql, tidb, postgresql, unknown)',
    trigger_source VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Event source that triggered forensics capture (alert_created, alert_escalated, db_diag_auto_incident, manual)',
    capture_status VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Honest forensics capture outcome status (succeeded, partial, timeout, unconfigured, permission_denied, unreachable, unsupported, drift)',
    captured_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC timestamp when this forensics snapshot row was recorded',
    is_clone TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1 when this snapshot cloned evidence from an earlier original measurement during cooldown; clones never renew cooldown',
    source_captured_at DATETIME(6) NULL COMMENT 'UTC timestamp of the original live target measurement; equals captured_at for original probes and preserves source measurement time on clones',
    capture_duration_ms INT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Wall-clock forensics capture duration in milliseconds',
    cooldown_bucket_key VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Deterministic per-target cooldown lookup key for cross-replica storm deduplication',
    summary_headline VARCHAR(256) NOT NULL DEFAULT '' COMMENT 'Single-line sanitized root-cause headline summarizing captured forensics findings',
    primary_root_cause_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Top deterministic RCA rule code when identified; NULL when no finding reached threshold',
    primary_confidence TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT 'Confidence score (0..100) for primary_root_cause_code',
    rca_conclusions_json JSON NOT NULL COMMENT 'Ordered deterministic RCA conclusions array JSON with bounded sanitized evidence',
    snapshot_json JSON NOT NULL COMMENT 'Sanitized zero-PII database black-box evidence JSON (sessions, root blockers, long transactions, replication, write storm tables, correlated changes)',
    error_code VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL COMMENT 'Controlled machine-readable error code when capture_status is degraded or failed',
    error_summary VARCHAR(256) NULL COMMENT 'Sanitized bounded non-secret summary when capture_status is degraded or failed',
    created_by_user_id BIGINT UNSIGNED NULL COMMENT 'Operator users.id when triggered manually; NULL for automatic background captures',
    created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) COMMENT 'UTC row creation timestamp',
    KEY idx_ifs_incident_time (incident_id, captured_at, id),
    KEY idx_ifs_resource_time (resource_id, captured_at, id),
    KEY idx_ifs_reusable (resource_id, target_generation, is_clone, source_captured_at, id),
    KEY idx_ifs_cooldown_bucket (cooldown_bucket_key, captured_at, id),
    KEY idx_ifs_captured (captured_at, id),
    KEY idx_ifs_alert (alert_id),
    KEY idx_ifs_created_by (created_by_user_id),
    CONSTRAINT chk_ifs_engine CHECK (engine IN ('mysql','tidb','postgresql','unknown')),
    CONSTRAINT chk_ifs_trigger CHECK (trigger_source IN ('alert_created','alert_escalated','db_diag_auto_incident','manual')),
    CONSTRAINT chk_ifs_status CHECK (capture_status IN ('succeeded','partial','timeout','unconfigured','permission_denied','unreachable','unsupported','drift')),
    CONSTRAINT chk_ifs_is_clone CHECK (is_clone IN (0, 1)),
    CONSTRAINT chk_ifs_confidence CHECK (primary_confidence <= 100),
    CONSTRAINT chk_ifs_gen CHECK (target_generation IS NULL OR target_generation >= 1),
    CONSTRAINT fk_ifs_incident FOREIGN KEY (incident_id) REFERENCES incidents(id) ON DELETE RESTRICT,
    CONSTRAINT fk_ifs_alert FOREIGN KEY (alert_id) REFERENCES alerts(id) ON DELETE RESTRICT,
    CONSTRAINT fk_ifs_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT,
    CONSTRAINT fk_ifs_created_by FOREIGN KEY (created_by_user_id) REFERENCES users(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Immutable zero-PII incident auto-forensics black-box evidence snapshots and deterministic RCA conclusions';

CREATE TABLE IF NOT EXISTS incident_forensics_capture_claims (
    resource_id BIGINT UNSIGNED NOT NULL PRIMARY KEY COMMENT 'Target database_instance CI resources.id currently undergoing a forensics probe',
    target_generation BIGINT UNSIGNED NOT NULL COMMENT 'Pinned db_diagnostic_targets.target_generation being probed',
    claim_token VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'Random unique lease token owned by the active probing worker for safe release',
    claimed_at DATETIME(6) NOT NULL COMMENT 'UTC timestamp when this capture claim lease was acquired',
    expires_at DATETIME(6) NOT NULL COMMENT 'UTC lease expiration timestamp after which another replica may atomically take over',
    KEY idx_ifcc_expires (expires_at),
    CONSTRAINT chk_ifcc_gen CHECK (target_generation >= 1),
    CONSTRAINT chk_ifcc_token CHECK (claim_token <> ''),
    CONSTRAINT fk_ifcc_resource FOREIGN KEY (resource_id) REFERENCES resources(id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='Short-lived cross-replica mutual-exclusion leases preventing concurrent forensics capture stampedes against the same database target';

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v121_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v121_down()
BEGIN
    IF EXISTS (SELECT 1 FROM incident_forensics_snapshots LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop incident_forensics_snapshots while forensics snapshot rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_table_workload_snapshots LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_table_workload_snapshots while table workload snapshot rows exist';
    END IF;
    IF EXISTS (SELECT 1 FROM db_table_workload_status LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot drop db_table_workload_status while table workload status rows exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v121_down();
DROP PROCEDURE guard_v121_down;

DROP TABLE IF EXISTS incident_forensics_capture_claims;
DROP TABLE IF EXISTS incident_forensics_snapshots;
DROP TABLE IF EXISTS db_table_workload_status;
DROP TABLE IF EXISTS db_table_workload_snapshots;
