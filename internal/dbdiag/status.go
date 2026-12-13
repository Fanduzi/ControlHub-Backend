package dbdiag

import (
	"fmt"
	"strings"

	"github.com/fan/controlhub/internal/model"
)

// CriticalBreach represents one measured critical database diagnostic condition
// shared by BOTH overview health evaluation and scheduled sweep auto-incidents
// so severity and paging can never diverge.
type CriticalBreach struct {
	Category string
	Summary  string
}

// EvaluateOverviewStatus computes healthy|warning|critical strictly from
// observed non-nil metrics and explicit channel failures without collapsing
// nil/unknown metrics into 0.
func EvaluateOverviewStatus(
	locks model.DBDiagLockSummary,
	replication model.DBDiagReplicationSummary,
	deadlocks model.DBDiagDeadlocksSummary,
	thresholds model.DBDiagThresholds,
) string {
	status, _ := EvaluateOverviewStatusAndBreaches(locks, replication, deadlocks, nil, nil, thresholds)
	return status
}

// EvaluateOverviewStatusFull extends EvaluateOverviewStatus with Wave 2
// PostgreSQL slot/XID headroom, TiCDC state/lag, and BinlogServer backup health.
func EvaluateOverviewStatusFull(
	locks model.DBDiagLockSummary,
	replication model.DBDiagReplicationSummary,
	deadlocks model.DBDiagDeadlocksSummary,
	pgBloat *model.DBDiagPGBloatXIDSummary,
	binlogBackup *model.DBDiagBinlogBackup,
	thresholds model.DBDiagThresholds,
) string {
	status, _ := EvaluateOverviewStatusAndBreaches(locks, replication, deadlocks, pgBloat, binlogBackup, thresholds)
	return status
}

// EvaluateOverviewStatusAndBreaches is the single authoritative evaluator for
// both overview severity and sweep auto-incident triggers.
//
// Invariants:
//   - Threshold value 0 ALWAYS disables that check (never matches >= 0).
//   - Nil/unknown/denied/unmeasured metrics NEVER trigger warnings or incidents.
//   - Status is critical if and only if at least one CriticalBreach is emitted.
func EvaluateOverviewStatusAndBreaches(
	locks model.DBDiagLockSummary,
	replication model.DBDiagReplicationSummary,
	deadlocks model.DBDiagDeadlocksSummary,
	pgBloat *model.DBDiagPGBloatXIDSummary,
	binlogBackup *model.DBDiagBinlogBackup,
	thresholds model.DBDiagThresholds,
) (string, []CriticalBreach) {
	status := model.DBDiagStatusHealthy
	var breaches []CriticalBreach
	seenCat := make(map[string]struct{})

	promoteWarning := func() {
		if status == model.DBDiagStatusHealthy {
			status = model.DBDiagStatusWarning
		}
	}
	addCritical := func(category, summary string) {
		status = model.DBDiagStatusCritical
		if _, exists := seenCat[category]; exists {
			return
		}
		seenCat[category] = struct{}{}
		breaches = append(breaches, CriticalBreach{
			Category: category,
			Summary:  summary,
		})
	}

	// 1. Lock waits, blocked sessions, and open transaction age.
	if locks.BlockedSessions != nil {
		if thresholds.BlockedSessionsCritical > 0 && *locks.BlockedSessions >= thresholds.BlockedSessionsCritical {
			addCritical("lock_wait_storm", fmt.Sprintf("Measured blocked sessions %d exceeded critical threshold %d", *locks.BlockedSessions, thresholds.BlockedSessionsCritical))
		} else if thresholds.BlockedSessionsWarning > 0 && *locks.BlockedSessions >= thresholds.BlockedSessionsWarning {
			promoteWarning()
		}
	}
	if locks.MaxLockWaitMs != nil {
		if thresholds.LockWaitCriticalMs > 0 && *locks.MaxLockWaitMs >= thresholds.LockWaitCriticalMs {
			addCritical("lock_wait_storm", fmt.Sprintf("Measured lock wait %dms exceeded critical threshold %dms", *locks.MaxLockWaitMs, thresholds.LockWaitCriticalMs))
		} else if thresholds.LockWaitWarningMs > 0 && *locks.MaxLockWaitMs >= thresholds.LockWaitWarningMs {
			promoteWarning()
		}
	}
	if locks.MaxTrxAgeSec != nil {
		if thresholds.TrxAgeCriticalSec > 0 && *locks.MaxTrxAgeSec >= thresholds.TrxAgeCriticalSec {
			addCritical("lock_wait_storm", fmt.Sprintf("Measured open transaction age %ds exceeded critical threshold %ds", *locks.MaxTrxAgeSec, thresholds.TrxAgeCriticalSec))
		} else if thresholds.TrxAgeWarningSec > 0 && *locks.MaxTrxAgeSec >= thresholds.TrxAgeWarningSec {
			promoteWarning()
		}
	}

	// 2. Replication channels, TiCDC state, and measured replication/TiCDC lag.
	for _, ch := range replication.Channels {
		if ch.State == "error" || ch.State == "stopped" {
			addCritical("replication_lag", fmt.Sprintf("Replication channel reported critical state=%s", ch.State))
			break
		}
	}
	if replication.TiCDC != nil && replication.TiCDC.Status == model.DBDiagExtStatusAvailable {
		hasFailed := replication.TiCDC.FailedOrStoppedCount > 0
		hasWarning := replication.TiCDC.WarningCount > 0
		if !hasFailed || !hasWarning {
			for _, cf := range replication.TiCDC.Changefeeds {
				if cf.State == "failed" || cf.State == "stopped" {
					hasFailed = true
				} else if cf.State == "warning" {
					hasWarning = true
				}
			}
		}
		if hasFailed {
			addCritical("replication_lag", "TiCDC changefeed is stopped or failed")
		} else if hasWarning {
			promoteWarning()
		}
	}
	var measuredLag *int64
	if replication.MaxLagMs != nil {
		measuredLag = replication.MaxLagMs
	} else if replication.TiCDC != nil && replication.TiCDC.Status == model.DBDiagExtStatusAvailable && replication.TiCDC.MaxLagMs != nil {
		measuredLag = replication.TiCDC.MaxLagMs
	}
	if measuredLag != nil {
		if thresholds.ReplicationLagCriticalMs > 0 && *measuredLag >= thresholds.ReplicationLagCriticalMs {
			addCritical("replication_lag", fmt.Sprintf("Measured replication lag %dms exceeded critical threshold %dms", *measuredLag, thresholds.ReplicationLagCriticalMs))
		} else if thresholds.ReplicationLagWarningMs > 0 && *measuredLag >= thresholds.ReplicationLagWarningMs {
			promoteWarning()
		}
	}

	// 3. Deadlock delta (measured only — never nil/first-sample/reset).
	if deadlocks.Delta != nil {
		if thresholds.DeadlockDeltaCritical > 0 && *deadlocks.Delta >= thresholds.DeadlockDeltaCritical {
			addCritical("deadlock_spike", fmt.Sprintf("Measured deadlock delta %d exceeded critical threshold %d", *deadlocks.Delta, thresholds.DeadlockDeltaCritical))
		} else if thresholds.DeadlockDeltaWarning > 0 && *deadlocks.Delta >= thresholds.DeadlockDeltaWarning {
			promoteWarning()
		}
	}

	// 4. PostgreSQL inactive replication slots.
	// Ordinary inactive slots are warnings; inactive slots with lost/unreserved
	// WAL status are critical in BOTH overview and auto-incidents.
	if replication.PGInactiveSlotCount != nil && *replication.PGInactiveSlotCount > 0 {
		hasCriticalSlot := replication.PGCriticalInactiveSlotCount != nil && *replication.PGCriticalInactiveSlotCount > 0
		if !hasCriticalSlot {
			for _, sl := range replication.PGSlots {
				ws := strings.ToLower(strings.TrimSpace(sl.WalStatus))
				if !sl.Active && (ws == "lost" || ws == "unreserved") {
					hasCriticalSlot = true
					break
				}
			}
		}
		if hasCriticalSlot {
			msg := fmt.Sprintf("Detected %d inactive PostgreSQL replication slot(s) with lost or unreserved WAL status", *replication.PGInactiveSlotCount)
			if replication.PGMaxSlotRetainedBytes != nil && *replication.PGMaxSlotRetainedBytes > 0 {
				msg = fmt.Sprintf("Detected %d inactive PostgreSQL replication slot(s) with lost or unreserved WAL status (max retained WAL %d bytes)", *replication.PGInactiveSlotCount, *replication.PGMaxSlotRetainedBytes)
			}
			addCritical("pg_slot_inactive", msg)
		} else {
			promoteWarning()
		}
	}

	// 5. PostgreSQL XID wraparound headroom (aligned thresholds across overview & incidents).
	if pgBloat != nil && pgBloat.Status == model.DBDiagCapAvailable {
		if pgBloat.MaxXIDWraparoundPct != nil {
			if *pgBloat.MaxXIDWraparoundPct >= 75.0 {
				addCritical("pg_xid_wraparound", fmt.Sprintf("Measured PostgreSQL XID wraparound ratio %.2f%% exceeded critical threshold 75.00%%", *pgBloat.MaxXIDWraparoundPct))
			} else if *pgBloat.MaxXIDWraparoundPct >= 50.0 {
				promoteWarning()
			}
		}
		if pgBloat.MaxXIDFreezeRatioPct != nil {
			if *pgBloat.MaxXIDFreezeRatioPct >= 95.0 {
				addCritical("pg_xid_wraparound", fmt.Sprintf("Measured PostgreSQL autovacuum freeze ratio %.2f%% exceeded critical threshold 95.00%%", *pgBloat.MaxXIDFreezeRatioPct))
			} else if *pgBloat.MaxXIDFreezeRatioPct >= 80.0 {
				promoteWarning()
			}
		}
	}

	// 6. BinlogServer backup health (ONLY when available; broken window chain or
	// genuine stopped/failed lifecycle state is critical; transitional states and
	// replication status=idle NEVER fabricate critical outages).
	if binlogBackup != nil && binlogBackup.Status == model.DBDiagExtStatusAvailable {
		st := strings.ToLower(strings.TrimSpace(binlogBackup.TaskState))
		repSt := strings.ToLower(strings.TrimSpace(binlogBackup.ReplicationStatus))
		chainBroken := (binlogBackup.WindowContinuous != nil && !*binlogBackup.WindowContinuous) || binlogBackup.WindowBreakCount > 0
		if st == "failed" || st == "stopped" || binlogBackup.CriticalFindingsCount > 0 || chainBroken {
			addCritical("binlog_backup_failed", fmt.Sprintf("BinlogServer backup task state=%s criticalFindings=%d windowBreaks=%d", binlogBackup.TaskState, binlogBackup.CriticalFindingsCount, binlogBackup.WindowBreakCount))
		} else if st == "retry_backoff" || st == "lease_degraded" || st == "rebuilding_file" || st == "stopping" ||
			repSt == "delayed" || repSt == "abnormal" ||
			binlogBackup.OpenFindingsCount > 0 || binlogBackup.UploadFailureCount > 0 {
			promoteWarning()
		}
	}

	return status, breaches
}
