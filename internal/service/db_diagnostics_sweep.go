package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

// DBDiagSweepSummary is the sanitized JSON summary persisted on each
// db_diagnostics_sweep scheduled job run.
type DBDiagSweepSummary struct {
	Selected         int   `json:"selected"`
	Probed           int   `json:"probed"`
	Healthy          int   `json:"healthy"`
	Warning          int   `json:"warning"`
	Critical         int   `json:"critical"`
	Unreachable      int   `json:"unreachable"`
	Skipped          int   `json:"skipped"`
	IncidentsCreated int   `json:"incidentsCreated"`
	PrunedSnapshots  int64 `json:"prunedSnapshots"`
}

// RunSweep executes one bounded HA db_diagnostics_sweep job run inside the
// caller's AccessScope context:
//   - Selects up to cfg.MaxTargetsPerRun enabled targets ordered fairly by
//     oldest/never-captured snapshot first.
//   - Probes each target with a bounded timeout strictly outside DB TXs.
//   - Persists snapshots and opens deduplicated internal auto-incidents ONLY
//     for measured critical signals when auto_incident_enabled = 1 (NEVER on
//     unknown, denied, missing, or unreachable samples).
//   - Prunes db_diagnostic_snapshots older than cfg.RetentionDays in bounded batches.
func (s *DBDiagnosticsService) RunSweep(ctx context.Context, cfg model.DBDiagnosticsSweepJobConfig) (DBDiagSweepSummary, error) {
	if s.keyring == nil {
		return DBDiagSweepSummary{}, errors.New("credential vault keyring is not configured")
	}
	if s.sweepRepo == nil {
		return DBDiagSweepSummary{}, errors.New("database diagnostics sweep repository is not configured")
	}
	maxTargets := cfg.MaxTargetsPerRun
	if maxTargets <= 0 || maxTargets > model.MaxDBDiagSweepTargetsPerRun {
		maxTargets = model.DefaultDBDiagSweepMaxTargets
	}
	retentionDays := cfg.RetentionDays
	if retentionDays <= 0 || retentionDays > model.MaxDBDiagRetentionDays {
		retentionDays = model.DefaultDBDiagRetentionDays
	}

	targets, err := s.sweepRepo.ListSweepTargets(ctx, maxTargets)
	if err != nil {
		return DBDiagSweepSummary{}, err
	}

	summary := DBDiagSweepSummary{Selected: len(targets)}
	for _, target := range targets {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		s.sweepOneTarget(ctx, target.ResourceID, &summary)
	}

	if ctx.Err() == nil {
		cutoff := s.clock.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
		pruned, pErr := s.sweepRepo.PruneOldSnapshots(ctx, cutoff, 500)
		if pErr != nil {
			return summary, pErr
		}
		summary.PrunedSnapshots = pruned
	}
	return summary, nil
}

func (s *DBDiagnosticsService) sweepOneTarget(ctx context.Context, resourceID uint64, summary *DBDiagSweepSummary) {
	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil || state == nil || state.OutOfScope || !state.Target.Enabled {
		summary.Skipped++
		return
	}
	if state.Live.Archived ||
		state.Live.ResourceType != "database_instance" ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort {
		summary.Skipped++
		return
	}

	release, err := s.acquireTargetSlot(resourceID)
	if err != nil {
		summary.Skipped++
		return
	}
	defer release()

	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
	if err != nil {
		summary.Skipped++
		return
	}

	timeout := dbDiagNonProdTimeout
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if tier == "" || tier == model.EnvironmentTierProduction {
		timeout = dbDiagProdTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
	opts := s.buildCollectOptions(state.Target)
	start := time.Now()
	ov, collectErr := s.collector.CollectOverview(probeCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin, state.Target.Thresholds, opts)
	elapsed := time.Since(start)
	now := s.clock.Now().UTC()
	if collectErr != nil {
		if errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch) ||
			errors.Is(collectErr, dbdiag.ErrUnsupportedEngine) ||
			errors.Is(collectErr, dbdiag.ErrDSNInvalid) ||
			errors.Is(collectErr, dbdiag.ErrDSNTargetBlocked) ||
			errors.Is(collectErr, dbdiag.ErrDSNTLSRequired) {
			s.recordPollMetric(state.Target.Engine, "rejected", elapsed)
			summary.Skipped++
			return
		}
		s.recordPollMetric(state.Target.Engine, "unreachable", elapsed)
		errCode := "db_diag_unreachable"
		_, _ = s.repo.RecordOverviewSnapshot(ctx, DBDiagOverviewSnapshotWrite{
			ResourceID:         state.Target.ResourceID,
			ExpectedGeneration: state.Target.TargetGeneration,
			Engine:             state.Target.Engine,
			ServerFlavor:       model.DBDiagFlavorUnknown,
			CapturedAt:         now,
			Status:             model.DBDiagStatusUnreachable,
			SummaryJSON:        `{"status":"unreachable"}`,
			ErrorCode:          &errCode,
		})
		summary.Probed++
		summary.Unreachable++
		// NEVER open an auto-incident on unreachable/unknown samples.
		return
	}

	var deadlockMeasuredAt *time.Time
	if ov.Deadlocks.TotalCount != nil {
		if ov.Deadlocks.MeasuredAt != nil && !ov.Deadlocks.MeasuredAt.IsZero() {
			ts := ov.Deadlocks.MeasuredAt.UTC().Truncate(time.Microsecond)
			deadlockMeasuredAt = &ts
		} else {
			ts := ov.CapturedAt.UTC().Truncate(time.Microsecond)
			deadlockMeasuredAt = &ts
		}
		ov.Deadlocks.MeasuredAt = deadlockMeasuredAt
	}
	var pgXIDFreezeRatio *float64
	if ov.PGBloatAndXID != nil && ov.PGBloatAndXID.MaxXIDFreezeRatioPct != nil {
		v := *ov.PGBloatAndXID.MaxXIDFreezeRatioPct
		pgXIDFreezeRatio = &v
	}

	snapRes, recErr := s.repo.RecordOverviewSnapshot(ctx, DBDiagOverviewSnapshotWrite{
		ResourceID:           state.Target.ResourceID,
		ExpectedGeneration:   state.Target.TargetGeneration,
		Engine:               state.Target.Engine,
		ServerFlavor:         ov.Server.Flavor,
		CapturedAt:           ov.CapturedAt,
		Status:               ov.Status,
		ActiveSessions:       ov.Locks.ActiveSessions,
		BlockedSessions:      ov.Locks.BlockedSessions,
		MaxLockWaitMs:        ov.Locks.MaxLockWaitMs,
		MaxTrxAgeSec:         ov.Locks.MaxTrxAgeSec,
		ReplicationLagMs:     ov.Replication.MaxLagMs,
		DeadlockTotal:        ov.Deadlocks.TotalCount,
		DeadlockMeasuredAt:   deadlockMeasuredAt,
		DeadlockStatsResetAt: ov.Deadlocks.StatsResetAt,
		PGXIDFreezeRatioPct:  pgXIDFreezeRatio,
		PGInactiveSlotCount:  ov.Replication.PGInactiveSlotCount,
		SummaryJSON:          buildSafeSnapshotSummaryJSON(ov),
		ErrorCode:            ov.ErrorCode,
		FinalizeWithDelta: func(delta *uint64) (string, string) {
			nextOv := ov
			nextOv.Deadlocks.Delta = delta
			nextOv.Status = dbdiag.EvaluateOverviewStatusFull(nextOv.Locks, nextOv.Replication, nextOv.Deadlocks, nextOv.PGBloatAndXID, nextOv.BinlogBackup, state.Target.Thresholds)
			return nextOv.Status, buildSafeSnapshotSummaryJSON(nextOv)
		},
	})
	if recErr != nil {
		s.recordPollMetric(state.Target.Engine, "error", elapsed)
		summary.Skipped++
		return
	}
	if snapRes.Persisted {
		ov.Deadlocks.Delta = snapRes.DeadlockDelta
		ov.Status = snapRes.Status
	}
	s.recordPollMetric(state.Target.Engine, ov.Status, elapsed)
	summary.Probed++
	switch ov.Status {
	case model.DBDiagStatusCritical:
		summary.Critical++
	case model.DBDiagStatusWarning:
		summary.Warning++
	default:
		summary.Healthy++
	}

	if !state.Target.AutoIncidentEnabled || !snapRes.Persisted {
		return
	}
	signals := evaluateCriticalIncidentSignals(state, ov, snapRes.DeadlockDelta)
	for _, sig := range signals {
		_, created, incErr := s.sweepRepo.UpsertDBDiagAutoIncident(ctx, sig, now)
		if incErr == nil && created {
			summary.IncidentsCreated++
		}
	}
}

func evaluateCriticalIncidentSignals(
	state *DBDiagTargetWithLiveState,
	ov dbdiag.OverviewResult,
	deadlockDelta *uint64,
) []DBDiagIncidentSignal {
	t := state.Target.Thresholds
	base := DBDiagIncidentSignal{
		ResourceID:      state.Target.ResourceID,
		ResourceName:    state.Live.ResourceName,
		Engine:          state.Target.Engine,
		Severity:        "p2",
		EnvironmentID:   state.Live.EnvironmentID,
		EnvironmentSlug: state.Live.EnvironmentSlug,
		OwnerID:         state.Live.OwnerID,
		OwningTeamID:    state.Live.OwningTeamID,
	}
	var out []DBDiagIncidentSignal

	// 1. Replication lag (measured only — never nil/unknown).
	if ov.Replication.MaxLagMs != nil && *ov.Replication.MaxLagMs >= t.ReplicationLagCriticalMs {
		sig := base
		sig.Category = "replication_lag"
		sig.Summary = fmt.Sprintf("Measured replication lag %dms exceeded critical threshold %dms", *ov.Replication.MaxLagMs, t.ReplicationLagCriticalMs)
		out = append(out, sig)
	} else if ov.Replication.TiCDC != nil && ov.Replication.TiCDC.MaxLagMs != nil && *ov.Replication.TiCDC.MaxLagMs >= t.ReplicationLagCriticalMs {
		sig := base
		sig.Category = "replication_lag"
		sig.Summary = fmt.Sprintf("Measured TiCDC lag %dms exceeded critical threshold %dms", *ov.Replication.TiCDC.MaxLagMs, t.ReplicationLagCriticalMs)
		out = append(out, sig)
	}

	// 2. Lock wait storm (measured only).
	if (ov.Locks.MaxLockWaitMs != nil && *ov.Locks.MaxLockWaitMs >= t.LockWaitCriticalMs) ||
		(ov.Locks.BlockedSessions != nil && *ov.Locks.BlockedSessions >= t.BlockedSessionsCritical) ||
		(ov.Locks.MaxTrxAgeSec != nil && *ov.Locks.MaxTrxAgeSec >= t.TrxAgeCriticalSec) {
		sig := base
		sig.Category = "lock_wait_storm"
		sig.Summary = "Measured database lock wait or open transaction duration crossed critical threshold"
		out = append(out, sig)
	}

	// 3. Deadlock spike (measured delta only — never nil/first-sample/reset).
	if deadlockDelta != nil && *deadlockDelta >= t.DeadlockDeltaCritical {
		sig := base
		sig.Category = "deadlock_spike"
		sig.Summary = fmt.Sprintf("Measured deadlock delta %d exceeded critical threshold %d", *deadlockDelta, t.DeadlockDeltaCritical)
		out = append(out, sig)
	}

	// 4. PostgreSQL inactive replication slots (measured count > 0 only).
	if ov.Replication.PGInactiveSlotCount != nil && *ov.Replication.PGInactiveSlotCount > 0 {
		sig := base
		sig.Category = "pg_slot_inactive"
		sig.Summary = fmt.Sprintf("Detected %d inactive PostgreSQL replication slot(s) retaining WAL", *ov.Replication.PGInactiveSlotCount)
		out = append(out, sig)
	}

	// 5. PostgreSQL XID wraparound headroom (measured freeze ratio >= 75% or wraparound >= 50%).
	if ov.PGBloatAndXID != nil {
		if (ov.PGBloatAndXID.MaxXIDFreezeRatioPct != nil && *ov.PGBloatAndXID.MaxXIDFreezeRatioPct >= 75.0) ||
			(ov.PGBloatAndXID.MaxXIDWraparoundPct != nil && *ov.PGBloatAndXID.MaxXIDWraparoundPct >= 50.0) {
			sig := base
			sig.Category = "pg_xid_wraparound"
			sig.Summary = "Measured PostgreSQL XID wraparound headroom crossed critical threshold"
			out = append(out, sig)
		}
	}

	// 6. BinlogServer backup failure (ONLY when BinlogServer responded available and reported failed/stopped/critical findings).
	if ov.BinlogBackup != nil && ov.BinlogBackup.Status == model.DBDiagExtStatusAvailable {
		st := strings.ToLower(strings.TrimSpace(ov.BinlogBackup.TaskState))
		if st == "error" || st == "failed" || st == "stopped" || ov.BinlogBackup.CriticalFindingsCount > 0 {
			sig := base
			sig.Category = "binlog_backup_failed"
			sig.Summary = fmt.Sprintf("BinlogServer backup task state=%s criticalFindings=%d", ov.BinlogBackup.TaskState, ov.BinlogBackup.CriticalFindingsCount)
			out = append(out, sig)
		}
	}

	return out
}
