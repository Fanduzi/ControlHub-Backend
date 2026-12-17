-- +goose Up
-- ControlHub v1.18.0: Widen ops_scheduled_jobs and ops_scheduled_job_runs
-- job_kind CHECK constraints to admit built-in daily db_health_digest jobs.
-- Zero rows are auto-seeded so cross-version Up/Down/Up rollbacks stay clean.

ALTER TABLE ops_scheduled_jobs
    DROP CHECK chk_sched_jobs_kind,
    ADD CONSTRAINT chk_sched_jobs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run','db_diagnostics_sweep','db_health_digest'));

ALTER TABLE ops_scheduled_job_runs
    DROP CHECK chk_sched_runs_kind,
    ADD CONSTRAINT chk_sched_runs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run','db_diagnostics_sweep','db_health_digest'));

-- +goose Down
DROP PROCEDURE IF EXISTS guard_v118_down;
-- +goose StatementBegin
CREATE PROCEDURE guard_v118_down()
BEGIN
    IF EXISTS (SELECT 1 FROM ops_scheduled_job_runs WHERE job_kind = 'db_health_digest' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow ops_scheduled_job_runs.job_kind while db_health_digest runs exist';
    END IF;
    IF EXISTS (SELECT 1 FROM ops_scheduled_jobs WHERE job_kind = 'db_health_digest' LIMIT 1) THEN
        SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'cannot narrow ops_scheduled_jobs.job_kind while db_health_digest jobs exist';
    END IF;
END;
-- +goose StatementEnd
CALL guard_v118_down();
DROP PROCEDURE guard_v118_down;

ALTER TABLE ops_scheduled_job_runs
    DROP CHECK chk_sched_runs_kind,
    ADD CONSTRAINT chk_sched_runs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run','db_diagnostics_sweep'));

ALTER TABLE ops_scheduled_jobs
    DROP CHECK chk_sched_jobs_kind,
    ADD CONSTRAINT chk_sched_jobs_kind CHECK (job_kind IN ('active_health_probe','tls_cert_scan','expiry_radar_sweep','runbook_dry_run','db_diagnostics_sweep'));
