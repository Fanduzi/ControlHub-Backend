package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

const sweepCleanupReserve = 5 * time.Second

// DBDiagSweepSummary is the sanitized JSON summary persisted on each
// db_diagnostics_sweep scheduled job run. LastCursorResourceID is durably
// carried in ops_scheduled_job_runs.summary_json so target rotation is
// completely independent of expiring snapshot retention windows.
type DBDiagSweepSummary struct {
	Selected             int    `json:"selected"`
	Probed               int    `json:"probed"`
	Healthy              int    `json:"healthy"`
	Warning              int    `json:"warning"`
	Critical             int    `json:"critical"`
	Unreachable          int    `json:"unreachable"`
	Skipped              int    `json:"skipped"`
	IncidentsCreated     int    `json:"incidentsCreated"`
	PrunedSnapshots      int64  `json:"prunedSnapshots"`
	LastCursorResourceID uint64 `json:"lastCursorResourceId"`
	PersistErrors        int    `json:"persistErrors,omitempty"`
	IncidentErrors       int    `json:"incidentErrors,omitempty"`
	BudgetExhausted      bool   `json:"budgetExhausted,omitempty"`
}

func parseDBDiagSweepCursor(raw json.RawMessage) (uint64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	var parsed struct {
		LastCursorResourceID *uint64 `json:"lastCursorResourceId"`
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil || parsed.LastCursorResourceID == nil {
		return 0, false
	}
	return *parsed.LastCursorResourceID, true
}

// RunSweep executes one bounded HA db_diagnostics_sweep run starting from
// cursor 0 (convenience entry point for direct callers and tests).
func (s *DBDiagnosticsService) RunSweep(ctx context.Context, cfg model.DBDiagnosticsSweepJobConfig) (DBDiagSweepSummary, error) {
	return s.RunSweepWithCursor(ctx, cfg, 0)
}

// RunSweepForJob executes one scheduled db_diagnostics_sweep run resuming from
// the job's durable lastCursorResourceId (read from lastRunSummaryJSON or
// ops_scheduled_job_runs for jobID) so pruning snapshots never erases rotation
// progress across HA replicas.
func (s *DBDiagnosticsService) RunSweepForJob(
	ctx context.Context,
	jobID uint64,
	lastRunSummaryJSON json.RawMessage,
	cfg model.DBDiagnosticsSweepJobConfig,
) (DBDiagSweepSummary, error) {
	cursor, found := parseDBDiagSweepCursor(lastRunSummaryJSON)
	if !found && jobID > 0 && s.sweepRepo != nil {
		loaded, err := s.sweepRepo.GetLastSweepCursor(ctx, jobID)
		if err != nil {
			return DBDiagSweepSummary{}, err
		}
		cursor = loaded
	}
	return s.RunSweepWithCursor(ctx, cfg, cursor)
}

// RunSweepWithCursor executes one bounded HA db_diagnostics_sweep job run
// inside the caller's AccessScope context starting strictly after
// afterResourceID and wrapping around by resource_id ASC:
//   - Selects up to cfg.MaxTargetsPerRun enabled targets via durable resource_id
//     keyset cursor completely independent of expiring snapshot retention.
//   - Probes each target with a bounded timeout strictly outside DB TXs while
//     reserving time for bounded scoped retention cleanup before ctx expires.
//   - Advances LastCursorResourceID for every attempted target (including skips
//     on drift/credential errors) so broken targets never starve tail targets.
//   - Persists snapshots and opens deduplicated internal auto-incidents ONLY
//     for measured critical signals (shared with Overview severity) when
//     auto_incident_enabled = 1 and generation/version/scope still match.
//   - Prunes expired db_diagnostic_snapshots strictly within the job's
//     AccessScope in bounded batches.
func (s *DBDiagnosticsService) RunSweepWithCursor(ctx context.Context, cfg model.DBDiagnosticsSweepJobConfig, afterResourceID uint64) (DBDiagSweepSummary, error) {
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

	targets, err := s.sweepRepo.ListSweepTargets(ctx, afterResourceID, maxTargets)
	if err != nil {
		return DBDiagSweepSummary{}, err
	}

	var probeDeadline time.Time
	if dl, hasDeadline := ctx.Deadline(); hasDeadline {
		rem := time.Until(dl)
		if rem > sweepCleanupReserve+time.Second {
			probeDeadline = dl.Add(-sweepCleanupReserve)
		} else if rem > 2*time.Second {
			probeDeadline = time.Now().Add(rem / 2)
		} else {
			probeDeadline = time.Now()
		}
	}

	summary := DBDiagSweepSummary{
		Selected:             len(targets),
		LastCursorResourceID: afterResourceID,
	}
	if len(targets) == 0 {
		summary.LastCursorResourceID = 0
	}
	for _, target := range targets {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		if !probeDeadline.IsZero() && !time.Now().Before(probeDeadline) {
			summary.BudgetExhausted = true
			break
		}
		s.sweepOneTarget(ctx, target.ResourceID, probeDeadline, &summary)
		summary.LastCursorResourceID = target.ResourceID
	}

	if ctx.Err() == nil {
		cutoff := s.clock.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
		pruned, pErr := s.sweepRepo.PruneOldSnapshots(ctx, cutoff, 500)
		if pErr != nil {
			return summary, pErr
		}
		summary.PrunedSnapshots = pruned
	}
	if summary.PersistErrors > 0 || summary.IncidentErrors > 0 {
		return summary, fmt.Errorf("db diagnostics sweep completed with persistence errors (persistErrors=%d incidentErrors=%d)", summary.PersistErrors, summary.IncidentErrors)
	}
	return summary, nil
}

func (s *DBDiagnosticsService) recordSweepAttemptMarker(
	ctx context.Context,
	state *DBDiagTargetWithLiveState,
	errCode string,
	now time.Time,
	summary *DBDiagSweepSummary,
) {
	if state == nil || !state.Target.Enabled {
		return
	}
	codeCopy := errCode
	markerBody, _ := json.Marshal(map[string]any{
		"status":       model.DBDiagStatusUnreachable,
		"sweepSkipped": true,
		"errorCode":    errCode,
	})
	if _, recErr := s.repo.RecordOverviewSnapshot(ctx, DBDiagOverviewSnapshotWrite{
		ResourceID:         state.Target.ResourceID,
		ExpectedGeneration: state.Target.TargetGeneration,
		Engine:             state.Target.Engine,
		ServerFlavor:       model.DBDiagFlavorUnknown,
		CapturedAt:         now,
		Status:             model.DBDiagStatusUnreachable,
		SummaryJSON:        string(markerBody),
		ErrorCode:          &codeCopy,
	}); recErr != nil {
		summary.PersistErrors++
	}
}

func (s *DBDiagnosticsService) sweepOneTarget(
	ctx context.Context,
	resourceID uint64,
	probeDeadline time.Time,
	summary *DBDiagSweepSummary,
) {
	state, err := s.repo.GetTargetWithLiveStateByResourceID(ctx, resourceID)
	if err != nil {
		summary.PersistErrors++
		summary.Skipped++
		return
	}
	if state == nil || state.OutOfScope || !state.Target.Enabled {
		summary.Skipped++
		return
	}
	now := s.clock.Now().UTC()
	if state.Live.Archived ||
		state.Live.ResourceType != "database_instance" ||
		strings.TrimSpace(state.Live.ProfileHost) == "" ||
		state.Live.ProfilePort < 1 || state.Live.ProfilePort > 65535 ||
		!strings.EqualFold(strings.TrimSpace(state.Live.ProfileHost), strings.TrimSpace(state.Target.BoundHost)) ||
		state.Live.ProfilePort != state.Target.BoundPort {
		s.recordSweepAttemptMarker(ctx, state, "db_diag_target_drift", now, summary)
		summary.Skipped++
		return
	}

	release, err := s.acquireTargetSlot(resourceID)
	if err != nil {
		s.recordSweepAttemptMarker(ctx, state, "query_rate_limited", now, summary)
		summary.Skipped++
		return
	}
	defer release()

	dsn, err := s.keyring.DecryptContext(ctx, DBDiagCredentialAAD(state.DiagCred.CredentialKind, state.DiagCred.SecretRef), state.DiagCred.DSNCiphertext)
	if err != nil {
		s.recordSweepAttemptMarker(ctx, state, "db_diag_credential_decrypt_failed", now, summary)
		summary.Skipped++
		return
	}

	timeout := dbDiagNonProdTimeout
	tier := strings.TrimSpace(state.Live.EnvironmentTier)
	if tier == "" || tier == model.EnvironmentTierProduction {
		timeout = dbDiagProdTimeout
	}
	if !probeDeadline.IsZero() {
		rem := time.Until(probeDeadline)
		if rem <= 0 {
			summary.BudgetExhausted = true
			return
		}
		if rem < timeout {
			timeout = rem
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	pin := dbdiag.TargetPin{Host: state.Live.ProfileHost, Port: state.Live.ProfilePort}
	opts := s.buildCollectOptions(state.Target)
	start := time.Now()
	ov, collectErr := s.collector.CollectOverview(probeCtx, state.Target.Engine, dsn, s.dsnPolicy(dbDiagProdTimeout), pin, state.Target.Thresholds, opts)
	elapsed := time.Since(start)
	now = s.clock.Now().UTC()
	if collectErr != nil {
		switch {
		case errors.Is(collectErr, dbdiag.ErrDSNHostPortMismatch):
			s.recordPollMetric(state.Target.Engine, "drift", elapsed)
			s.recordSweepAttemptMarker(ctx, state, "db_diag_target_drift", now, summary)
			summary.Skipped++
			return
		case errors.Is(collectErr, dbdiag.ErrUnsupportedEngine):
			s.recordPollMetric(state.Target.Engine, "unsupported", elapsed)
			s.recordSweepAttemptMarker(ctx, state, "db_diag_target_unsupported", now, summary)
			summary.Skipped++
			return
		case errors.Is(collectErr, dbdiag.ErrCredentialOverprivileged):
			s.recordPollMetric(state.Target.Engine, "rejected", elapsed)
			s.recordSweepAttemptMarker(ctx, state, "db_diag_credential_overprivileged", now, summary)
			summary.Skipped++
			return
		case errors.Is(collectErr, dbdiag.ErrDSNInvalid),
			errors.Is(collectErr, dbdiag.ErrDSNTargetBlocked),
			errors.Is(collectErr, dbdiag.ErrDSNTLSRequired):
			s.recordPollMetric(state.Target.Engine, "rejected", elapsed)
			s.recordSweepAttemptMarker(ctx, state, "db_diag_dsn_rejected", now, summary)
			summary.Skipped++
			return
		}
		s.recordPollMetric(state.Target.Engine, "unreachable", elapsed)
		errCode := "db_diag_unreachable"
		if _, recErr := s.repo.RecordOverviewSnapshot(ctx, DBDiagOverviewSnapshotWrite{
			ResourceID:         state.Target.ResourceID,
			ExpectedGeneration: state.Target.TargetGeneration,
			Engine:             state.Target.Engine,
			ServerFlavor:       model.DBDiagFlavorUnknown,
			CapturedAt:         now,
			Status:             model.DBDiagStatusUnreachable,
			SummaryJSON:        `{"status":"unreachable"}`,
			ErrorCode:          &errCode,
		}); recErr != nil {
			summary.PersistErrors++
		}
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
		summary.PersistErrors++
		summary.Skipped++
		return
	}
	if snapRes.Persisted {
		ov.Deadlocks.Delta = snapRes.DeadlockDelta
		ov.Status = snapRes.Status
		if s.slowQueryRepo != nil && ov.SlowDigests.Status == model.DBDiagCapAvailable && len(ov.SlowDigests.Items) > 0 {
			if _, sqErr := s.slowQueryRepo.RecordSlowQuerySnapshotBatch(
				ctx,
				state.Target.ResourceID,
				state.Target.TargetGeneration,
				state.Target.Engine,
				ov.CapturedAt,
				ov.SlowDigests.Items,
			); sqErr != nil {
				summary.PersistErrors++
			}
		}
		// Bounded best-effort table workload & health profile collection (never slows or breaks overview sweep).
		s.collectSweepTableWorkload(ctx, state, dsn, pin, probeDeadline)
		s.collectSweepHealthProfile(ctx, state, ov, probeDeadline)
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
		incID, created, incErr := s.sweepRepo.UpsertDBDiagAutoIncident(ctx, sig, now)
		if incErr != nil {
			summary.IncidentErrors++
			continue
		}
		if created {
			summary.IncidentsCreated++
			if s.forensicsTrigger != nil && incID > 0 {
				ovCopy := ov
				stateCopy := *state
				s.forensicsTrigger(ForensicsCaptureJob{
					IncidentID:           incID,
					ResourceID:           state.Target.ResourceID,
					TriggerSource:        model.ForensicsTriggerDBDiagAutoIncident,
					PreCollectedOverview: &ovCopy,
					PreCollectedTarget:   &stateCopy,
				})
			}
		}
	}
}

func evaluateCriticalIncidentSignals(
	state *DBDiagTargetWithLiveState,
	ov dbdiag.OverviewResult,
	deadlockDelta *uint64,
) []DBDiagIncidentSignal {
	dl := ov.Deadlocks
	dl.Delta = deadlockDelta
	_, breaches := dbdiag.EvaluateOverviewStatusAndBreaches(
		ov.Locks,
		ov.Replication,
		dl,
		ov.PGBloatAndXID,
		ov.BinlogBackup,
		state.Target.Thresholds,
	)
	if len(breaches) == 0 {
		return nil
	}
	base := DBDiagIncidentSignal{
		ResourceID:            state.Target.ResourceID,
		ExpectedGeneration:    state.Target.TargetGeneration,
		ExpectedTargetVersion: state.Target.Version,
		ResourceName:          state.Live.ResourceName,
		Engine:                state.Target.Engine,
		Severity:              "p2",
		EnvironmentID:         state.Live.EnvironmentID,
		EnvironmentSlug:       state.Live.EnvironmentSlug,
		OwnerID:               state.Live.OwnerID,
		OwningTeamID:          state.Live.OwningTeamID,
	}
	out := make([]DBDiagIncidentSignal, 0, len(breaches))
	for _, b := range breaches {
		sig := base
		sig.Category = b.Category
		sig.Summary = b.Summary
		out = append(out, sig)
	}
	return out
}
