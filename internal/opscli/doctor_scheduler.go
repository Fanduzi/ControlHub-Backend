package opscli

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/config"
)

// checkDoctorBuiltinScheduler executes Check #11 (builtin_scheduler):
// validates CONTROLHUB_BUILTIN_SCHEDULER and probe SSRF env configuration via
// config.ParseSchedulerConfig, verifies read-only access to the Phase 2
// scheduler/TLS/expiry tables, and reports enabled job counts plus any stuck
// expired leases (warn if stuck leases exist, ok otherwise). Zero secrets or
// raw SQL errors are ever emitted (W2-P0-8).
func checkDoctorBuiltinScheduler(ctx context.Context, getenv func(string) string, db *sql.DB) DoctorCheck {
	schedCfg, err := config.ParseSchedulerConfig(getenv)
	if err != nil {
		return DoctorCheck{
			Name:    "builtin_scheduler",
			Status:  DoctorFail,
			Message: err.Error(),
		}
	}

	details := map[string]any{
		"enabled":             schedCfg.Enabled,
		"pollIntervalSec":     int(schedCfg.PollInterval / time.Second),
		"leaseDurationSec":    int(schedCfg.LeaseDuration / time.Second),
		"concurrency":         schedCfg.Concurrency,
		"probeAllowPrivate":   schedCfg.ProbeAllowPrivate,
		"probeAllowCidrCount": len(schedCfg.ProbeAllowCIDRs),
	}

	if db == nil {
		return DoctorCheck{
			Name:    "builtin_scheduler",
			Status:  DoctorOK,
			Message: "scheduler config valid (table check skipped: database connection unavailable)",
			Details: details,
		}
	}

	qCtx, cancel := context.WithTimeout(ctx, doctorDBTimeout)
	defer cancel()

	var totalJobs, enabledJobs, stuckExpiredLeases int
	if err := db.QueryRowContext(qCtx, `
		select
			count(*),
			coalesce(sum(case when enabled = 1 then 1 else 0 end), 0),
			coalesce(sum(case when status = 'running' and claimable_at <= utc_timestamp(6) then 1 else 0 end), 0)
		from ops_scheduled_jobs
	`).Scan(&totalJobs, &enabledJobs, &stuckExpiredLeases); err != nil {
		return DoctorCheck{
			Name:    "builtin_scheduler",
			Status:  DoctorFail,
			Message: "ops_scheduled_jobs table is not accessible (run `controlhub migrate up`)",
			Details: details,
		}
	}

	var tlsCertCount int
	if err := db.QueryRowContext(qCtx, `select count(*) from resource_tls_certificates`).Scan(&tlsCertCount); err != nil {
		return DoctorCheck{
			Name:    "builtin_scheduler",
			Status:  DoctorFail,
			Message: "resource_tls_certificates table is not accessible (run `controlhub migrate up`)",
			Details: details,
		}
	}

	var expiryDispatchCount int
	if err := db.QueryRowContext(qCtx, `select count(*) from expiry_alert_dispatches`).Scan(&expiryDispatchCount); err != nil {
		return DoctorCheck{
			Name:    "builtin_scheduler",
			Status:  DoctorFail,
			Message: "expiry_alert_dispatches table is not accessible (run `controlhub migrate up`)",
			Details: details,
		}
	}

	details["totalJobs"] = totalJobs
	details["enabledJobs"] = enabledJobs
	details["stuckExpiredLeases"] = stuckExpiredLeases
	details["tlsCertificateSnapshots"] = tlsCertCount
	details["expiryAlertDispatches"] = expiryDispatchCount

	if stuckExpiredLeases > 0 {
		return DoctorCheck{
			Name:    "builtin_scheduler",
			Status:  DoctorWarn,
			Message: fmt.Sprintf("built-in scheduler has %d stuck expired lease(s) across %d total job(s) (%d enabled, including any disabled jobs); inspect replica health and /ops/schedules", stuckExpiredLeases, totalJobs, enabledJobs),
			Details: details,
		}
	}

	state := "enabled"
	if !schedCfg.Enabled {
		state = "disabled"
	}
	return DoctorCheck{
		Name:    "builtin_scheduler",
		Status:  DoctorOK,
		Message: fmt.Sprintf("built-in scheduler %s (%d enabled / %d total job(s), 0 stuck leases)", state, enabledJobs, totalJobs),
		Details: details,
	}
}
