package service

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// ForensicsRCAInput bundles all sanitized evidence consumed by the
// deterministic 9-rule RCA engine.
type ForensicsRCAInput struct {
	ResourceID    *uint64
	Engine        string
	CaptureStatus string
	CapturedAt    time.Time
	ErrorSummary  string
	Capabilities  *model.DBDiagCapabilities
	Payload       model.ForensicsSnapshotPayload
}

// ForensicsRCAResult contains the deterministically ordered conclusions and
// derived top headline / primary code / confidence.
type ForensicsRCAResult struct {
	Conclusions          []model.ForensicsRCAConclusion
	SummaryHeadline      string
	PrimaryRootCauseCode *string
	PrimaryConfidence    int
}

// EvaluateDeterministicForensicsRCA evaluates all 9 deterministic RCA rules
// strictly from sanitized black-box telemetry and correlated control-plane
// changes (zero LLM calls, zero raw SQL literals).
func EvaluateDeterministicForensicsRCA(in ForensicsRCAInput) ForensicsRCAResult {
	diagBase := "/databases"
	if in.ResourceID != nil && *in.ResourceID > 0 {
		diagBase = fmt.Sprintf("/databases/%d/diagnostics", *in.ResourceID)
	}
	p := in.Payload
	conclusions := make([]model.ForensicsRCAConclusion, 0, 9)

	// Rule 1: lock_blocking_chain
	blocked := uint64(0)
	if p.BlockedSessions != nil {
		blocked = *p.BlockedSessions
	}
	maxWaitMs := uint64(0)
	if p.MaxLockWaitMs != nil {
		maxWaitMs = *p.MaxLockWaitMs
	}
	if blocked >= 1 || maxWaitMs >= 5000 || len(p.RootBlockers) > 0 {
		sev := model.ForensicsRCASeverityWarning
		conf := 78
		if blocked >= 3 || maxWaitMs >= 10000 {
			sev = model.ForensicsRCASeverityCritical
			conf = 90
		}
		if len(p.RootBlockers) > 0 {
			conf += 4
		}
		if blocked >= 6 && maxWaitMs >= 15000 {
			conf = 95
		}
		if conf > 98 {
			conf = 98
		}
		ev := []model.ForensicsRCAEvidence{
			{Label: "blockedSessions", Value: strconv.FormatUint(blocked, 10)},
			{Label: "maxLockWaitMs", Value: strconv.FormatUint(maxWaitMs, 10)},
		}
		title := "Lock Contention Detected"
		summary := fmt.Sprintf("%d blocked sessions observed with max lock wait %dms; no single confirmed root blocker (possible mutual lock wait cycle or incomplete wait graph).", blocked, maxWaitMs)
		action := "Inspect contending sessions and lock wait cycles in Database Diagnostics before issuing a governed kill/cancel."
		if len(p.RootBlockers) > 0 {
			rb := p.RootBlockers[0]
			ev = append(ev, model.ForensicsRCAEvidence{Label: "rootBlockerSessionId", Value: rb.SessionID})
			title = "Lock Blocking Chain Detected"
			summary = fmt.Sprintf("%d sessions blocked up to %.1fs behind root blocker session #%s.", blocked, float64(maxWaitMs)/1000.0, rb.SessionID)
			action = "Inspect root blocker sessions and open transactions in Database Diagnostics before issuing a governed kill/cancel."
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:              model.ForensicsRCALockBlockingChain,
			Severity:          sev,
			Confidence:        conf,
			Title:             title,
			Summary:           summary,
			Evidence:          ev,
			RecommendedAction: action,
			DiagnosticsPath:   diagBase,
		})
	}

	// Find hottest write-storm table for Rules 2 & 3.
	var topWrite *model.ForensicsWriteStormTable
	for i := range p.WriteStormTables {
		if p.WriteStormTables[i].RowsAffected > 0 {
			topWrite = &p.WriteStormTables[i]
			break
		}
	}

	// Rule 2: write_storm_replication_lag
	topSurge, hasTopSurge := derefFloat64(topWriteSurge(topWrite))
	if p.ReplicationLagMs != nil && *p.ReplicationLagMs >= 2000 && topWrite != nil && (topWrite.WriteSharePct >= 30.0 || (hasTopSurge && topSurge >= 2.0)) {
		lagMs := *p.ReplicationLagMs
		sev := model.ForensicsRCASeverityWarning
		conf := 80
		if lagMs >= 10000 || (lagMs >= 5000 && hasTopSurge && topSurge >= 3.0) {
			sev = model.ForensicsRCASeverityCritical
			conf = 91
		}
		ev := []model.ForensicsRCAEvidence{
			{Label: "replicationLagMs", Value: strconv.FormatInt(lagMs, 10)},
			{Label: "culpritTable", Value: topWrite.TableKey},
			{Label: "writeSharePct", Value: fmt.Sprintf("%.1f%%", topWrite.WriteSharePct)},
		}
		summary := fmt.Sprintf("Replication lag reached %dms while %s drove %.1f%% of writes.", lagMs, topWrite.TableKey, topWrite.WriteSharePct)
		if hasTopSurge {
			ev = append(ev, model.ForensicsRCAEvidence{Label: "surgeRatio", Value: fmt.Sprintf("%.1fx", topSurge)})
			summary = fmt.Sprintf("Replication lag reached %dms while %s drove %.1f%% of writes (%.1fx baseline).", lagMs, topWrite.TableKey, topWrite.WriteSharePct, topSurge)
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:              model.ForensicsRCAWriteStormReplicationLag,
			Severity:          sev,
			Confidence:        conf,
			Title:             "Write Storm Driving Replication Lag",
			Summary:           summary,
			Evidence:          ev,
			RecommendedAction: "Throttle batch writes on the culprit table and review table workload attribution digests.",
			DiagnosticsPath:   diagBase + "?tab=workload&table=" + topWrite.TableKey,
		})
	}

	// Rule 3: table_write_storm
	if topWrite != nil && ((hasTopSurge && topSurge >= 2.5) || (topWrite.RowsAffected >= 10000 && topWrite.WriteSharePct >= 50.0)) {
		sev := model.ForensicsRCASeverityWarning
		conf := 76
		if (hasTopSurge && topSurge >= 4.0) || topWrite.RowsAffected >= 100000 {
			sev = model.ForensicsRCASeverityCritical
			conf = 88
		}
		ev := []model.ForensicsRCAEvidence{
			{Label: "tableKey", Value: topWrite.TableKey},
			{Label: "dominantOp", Value: topWrite.DominantOp},
			{Label: "rowsAffected", Value: strconv.FormatUint(topWrite.RowsAffected, 10)},
		}
		summary := fmt.Sprintf("%s experienced heavy %s write load (%d rows, %.1f%% write share).", topWrite.TableKey, topWrite.DominantOp, topWrite.RowsAffected, topWrite.WriteSharePct)
		if hasTopSurge {
			ev = append(ev, model.ForensicsRCAEvidence{Label: "surgeRatio", Value: fmt.Sprintf("%.1fx", topSurge)})
			summary = fmt.Sprintf("%s experienced a %s surge (%d rows, %.1f%% write share, %.1fx baseline).", topWrite.TableKey, topWrite.DominantOp, topWrite.RowsAffected, topWrite.WriteSharePct, topSurge)
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:              model.ForensicsRCATableWriteStorm,
			Severity:          sev,
			Confidence:        conf,
			Title:             "Table Write Storm Attributed",
			Summary:           summary,
			Evidence:          ev,
			RecommendedAction: "Inspect AST-attributed write digests in the Table Workload tab and throttle offending batch jobs.",
			DiagnosticsPath:   diagBase + "?tab=workload&table=" + topWrite.TableKey,
		})
	}

	// Rule 4: long_running_transaction
	maxTrx := uint64(0)
	if p.MaxTrxAgeSec != nil {
		maxTrx = *p.MaxTrxAgeSec
	}
	if len(p.LongTransactions) > 0 && p.LongTransactions[0].AgeSec > maxTrx {
		maxTrx = p.LongTransactions[0].AgeSec
	}
	if maxTrx >= 60 {
		sev := model.ForensicsRCASeverityWarning
		conf := 76
		if maxTrx >= 300 {
			sev = model.ForensicsRCASeverityCritical
			conf = 89
		}
		ev := []model.ForensicsRCAEvidence{
			{Label: "maxTrxAgeSec", Value: strconv.FormatUint(maxTrx, 10)},
			{Label: "longTransactionCount", Value: strconv.Itoa(len(p.LongTransactions))},
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:              model.ForensicsRCALongRunningTransaction,
			Severity:          sev,
			Confidence:        conf,
			Title:             "Long-Running Transaction Detected",
			Summary:           fmt.Sprintf("Oldest open transaction has remained active for %ds, holding undo/MVCC history and locks.", maxTrx),
			Evidence:          ev,
			RecommendedAction: "Review idle-in-transaction or long-running sessions in Database Diagnostics and terminate stale sessions if safe.",
			DiagnosticsPath:   diagBase,
		})
	}

	// Rule 5: deadlock_burst
	if p.DeadlockDelta != nil && *p.DeadlockDelta >= 1 {
		dl := *p.DeadlockDelta
		sev := model.ForensicsRCASeverityWarning
		conf := 82
		if dl >= 5 {
			sev = model.ForensicsRCASeverityCritical
			conf = 93
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:       model.ForensicsRCADeadlockBurst,
			Severity:   sev,
			Confidence: conf,
			Title:      "Deadlock Burst Observed",
			Summary:    fmt.Sprintf("Detected %d new deadlock(s) during the incident capture window.", dl),
			Evidence: []model.ForensicsRCAEvidence{
				{Label: "deadlockDelta", Value: strconv.FormatUint(dl, 10)},
			},
			RecommendedAction: "Check lock acquisition ordering and index selectivity in the Deadlocks & Slow Digests tabs.",
			DiagnosticsPath:   diagBase + "?tab=deadlocks",
		})
	}

	// Rule 6: pg_xid_or_slot_pressure
	pgXID := float64(0)
	if p.Replication.PGMaxXIDFreezeRatioPct != nil {
		pgXID = *p.Replication.PGMaxXIDFreezeRatioPct
	}
	pgInactiveSlots := uint64(0)
	if p.Replication.PGInactiveSlotCount != nil {
		pgInactiveSlots = *p.Replication.PGInactiveSlotCount
	}
	if pgXID >= 50.0 || pgInactiveSlots >= 1 {
		sev := model.ForensicsRCASeverityWarning
		conf := 83
		if pgXID >= 75.0 || pgInactiveSlots >= 2 {
			sev = model.ForensicsRCASeverityCritical
			conf = 94
		}
		ev := []model.ForensicsRCAEvidence{}
		if p.Replication.PGMaxXIDFreezeRatioPct != nil {
			ev = append(ev, model.ForensicsRCAEvidence{Label: "pgMaxXidFreezeRatioPct", Value: fmt.Sprintf("%.1f%%", pgXID)})
		}
		if p.Replication.PGInactiveSlotCount != nil {
			ev = append(ev, model.ForensicsRCAEvidence{Label: "pgInactiveSlotCount", Value: strconv.FormatUint(pgInactiveSlots, 10)})
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:              model.ForensicsRCAPGXIDOrSlotPressure,
			Severity:          sev,
			Confidence:        conf,
			Title:             "PostgreSQL XID Wraparound or Inactive Slot Pressure",
			Summary:           fmt.Sprintf("PostgreSQL freeze ratio %.1f%% with %d inactive replication slot(s) retaining WAL/xmin.", pgXID, pgInactiveSlots),
			Evidence:          ev,
			RecommendedAction: "Open PG Maintenance Advisor to run VACUUM FREEZE on oldest tables or drop abandoned replication slots.",
			DiagnosticsPath:   diagBase + "?tab=pgMaintenance",
		})
	}

	// Rule 7: correlated_recent_change
	if len(p.CorrelatedChanges) > 0 {
		latest := p.CorrelatedChanges[0]
		sev := model.ForensicsRCASeverityInfo
		conf := 64
		age := in.CapturedAt.Sub(latest.OccurredAt)
		if age < 0 {
			age = 0
		}
		if age <= 2*time.Hour || latest.Status == "executing" || latest.Status == "in_progress" || latest.Status == "failed" {
			sev = model.ForensicsRCASeverityWarning
			conf = 78
		}
		if age <= 30*time.Minute {
			conf = 82
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:       model.ForensicsRCACorrelatedRecentChange,
			Severity:   sev,
			Confidence: conf,
			Title:      "Recent Change or Deployment Correlated",
			Summary:    fmt.Sprintf("%s %s (%s) occurred within the 24h change correlation window.", strings.ToUpper(latest.Kind), latest.Key, latest.Status),
			Evidence: []model.ForensicsRCAEvidence{
				{Label: "changeKind", Value: latest.Kind},
				{Label: "changeKey", Value: latest.Key},
				{Label: "status", Value: latest.Status},
				{Label: "correlatedCount", Value: strconv.Itoa(len(p.CorrelatedChanges))},
			},
			RecommendedAction: "Verify the recent change/rollout/deployment diff and prepare rollback if regressions match.",
			DiagnosticsPath:   latest.Href,
		})
	}

	// Rule 8: connection_saturation
	if p.ActiveSessions != nil && (*p.ActiveSessions >= 50 || (*p.ActiveSessions >= 25 && p.OverviewStatus == model.DBDiagStatusCritical)) {
		active := *p.ActiveSessions
		sev := model.ForensicsRCASeverityWarning
		conf := 74
		if active >= 100 {
			sev = model.ForensicsRCASeverityCritical
			conf = 87
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:       model.ForensicsRCAConnectionSaturation,
			Severity:   sev,
			Confidence: conf,
			Title:      "Elevated Active Session Concurrency",
			Summary:    fmt.Sprintf("%d active database sessions observed concurrently during incident capture.", active),
			Evidence: []model.ForensicsRCAEvidence{
				{Label: "activeSessions", Value: strconv.FormatUint(active, 10)},
				{Label: "overviewStatus", Value: p.OverviewStatus},
			},
			RecommendedAction: "Check connection pool saturation, slow queries, and lock waits in Database Diagnostics.",
			DiagnosticsPath:   diagBase,
		})
	}

	// Rule 9: telemetry_incomplete
	incompleteReasons := collectTelemetryGaps(in.CaptureStatus, in.Capabilities, in.ErrorSummary)
	if len(incompleteReasons) > 0 {
		sev := model.ForensicsRCASeverityInfo
		conf := 70
		if in.CaptureStatus != model.ForensicsStatusSucceeded && in.CaptureStatus != model.ForensicsStatusPartial {
			sev = model.ForensicsRCASeverityWarning
			conf = 85
		}
		conclusions = append(conclusions, model.ForensicsRCAConclusion{
			Code:       model.ForensicsRCATelemetryIncomplete,
			Severity:   sev,
			Confidence: conf,
			Title:      "Forensics Telemetry Incomplete",
			Summary:    strings.Join(incompleteReasons, " "),
			Evidence: []model.ForensicsRCAEvidence{
				{Label: "captureStatus", Value: in.CaptureStatus},
			},
			RecommendedAction: "Verify diagnostic target binding, network reachability, and least-privilege telemetry views.",
			DiagnosticsPath:   diagBase,
		})
	}

	sort.SliceStable(conclusions, func(i, j int) bool {
		// Always rank concrete root causes above telemetry_incomplete unless no concrete findings exist.
		ti := conclusions[i].Code == model.ForensicsRCATelemetryIncomplete
		tj := conclusions[j].Code == model.ForensicsRCATelemetryIncomplete
		if ti != tj {
			return !ti
		}
		si := forensicsSeverityRank(conclusions[i].Severity)
		sj := forensicsSeverityRank(conclusions[j].Severity)
		if si != sj {
			return si < sj
		}
		if conclusions[i].Confidence != conclusions[j].Confidence {
			return conclusions[i].Confidence > conclusions[j].Confidence
		}
		return conclusions[i].Code < conclusions[j].Code
	})

	res := ForensicsRCAResult{
		Conclusions: conclusions,
	}
	if len(conclusions) > 0 {
		top := conclusions[0]
		code := top.Code
		res.PrimaryRootCauseCode = &code
		res.PrimaryConfidence = top.Confidence
		res.SummaryHeadline = buildForensicsHeadline(top, p)
	} else {
		res.SummaryHeadline = fmt.Sprintf("Database telemetry captured (%s); no acute anomaly threshold breached", in.CaptureStatus)
	}
	return res
}

func forensicsSeverityRank(sev string) int {
	switch sev {
	case model.ForensicsRCASeverityCritical:
		return 1
	case model.ForensicsRCASeverityWarning:
		return 2
	default:
		return 3
	}
}

func collectTelemetryGaps(captureStatus string, caps *model.DBDiagCapabilities, errSummary string) []string {
	var reasons []string
	switch captureStatus {
	case model.ForensicsStatusSucceeded:
		// Check if any core panel was degraded even when overall capture succeeded.
	case model.ForensicsStatusPartial:
		if strings.TrimSpace(errSummary) != "" {
			reasons = append(reasons, strings.TrimSpace(errSummary))
		} else {
			reasons = append(reasons, "Some database diagnostic panels were unavailable or denied during capture.")
		}
	case model.ForensicsStatusTimeout:
		reasons = append(reasons, "Read-only forensics probe exceeded the 5s hard timeout.")
	case model.ForensicsStatusUnconfigured:
		reasons = append(reasons, "No diagnostic target is configured for this database instance.")
	case model.ForensicsStatusPermissionDenied:
		reasons = append(reasons, "Diagnostic credential lacked required read-only telemetry permissions.")
	case model.ForensicsStatusUnreachable:
		reasons = append(reasons, "Target database was unreachable during forensics capture.")
	case model.ForensicsStatusUnsupported:
		reasons = append(reasons, "Target database engine is not supported by automated forensics.")
	case model.ForensicsStatusDrift:
		reasons = append(reasons, "Target database endpoint drifted from the pinned CMDB host/port binding.")
	}
	if caps != nil {
		var gaps []string
		if caps.Sessions != "" && caps.Sessions != model.DBDiagCapAvailable {
			gaps = append(gaps, "sessions="+caps.Sessions)
		}
		if caps.Locks != "" && caps.Locks != model.DBDiagCapAvailable {
			gaps = append(gaps, "locks="+caps.Locks)
		}
		if caps.Deadlocks == model.DBDiagCapDenied || caps.Deadlocks == model.DBDiagCapDisabled {
			gaps = append(gaps, "deadlocks="+caps.Deadlocks)
		}
		if len(gaps) > 0 {
			reasons = append(reasons, "Degraded panels: "+strings.Join(gaps, ", ")+".")
		}
	}
	if strings.TrimSpace(errSummary) != "" && len(reasons) == 0 {
		reasons = append(reasons, strings.TrimSpace(errSummary))
	}
	return reasons
}

func buildForensicsHeadline(top model.ForensicsRCAConclusion, p model.ForensicsSnapshotPayload) string {
	switch top.Code {
	case model.ForensicsRCALockBlockingChain:
		blocked := uint64(0)
		if p.BlockedSessions != nil {
			blocked = *p.BlockedSessions
		}
		waitMs := uint64(0)
		if p.MaxLockWaitMs != nil {
			waitMs = *p.MaxLockWaitMs
		}
		if len(p.RootBlockers) == 0 {
			return fmt.Sprintf("Lock contention (%d blocked sessions, max wait %dms, no confirmed root blocker)", blocked, waitMs)
		}
		return fmt.Sprintf("Lock blocking chain (%d blocked sessions, max wait %dms)", blocked, waitMs)
	case model.ForensicsRCAWriteStormReplicationLag:
		lag := int64(0)
		if p.ReplicationLagMs != nil {
			lag = *p.ReplicationLagMs
		}
		if len(p.WriteStormTables) > 0 {
			return fmt.Sprintf("Write storm on %s driving %dms replication lag", p.WriteStormTables[0].TableKey, lag)
		}
		return fmt.Sprintf("Write storm driving %dms replication lag", lag)
	case model.ForensicsRCATableWriteStorm:
		if len(p.WriteStormTables) > 0 {
			t := p.WriteStormTables[0]
			if t.SurgeRatio != nil {
				return fmt.Sprintf("Table write storm on %s (%s, %.1fx baseline)", t.TableKey, t.DominantOp, *t.SurgeRatio)
			}
			return fmt.Sprintf("Table write storm on %s (%s, %.1f%% write share)", t.TableKey, t.DominantOp, t.WriteSharePct)
		}
		return top.Title
	case model.ForensicsRCALongRunningTransaction:
		if p.MaxTrxAgeSec != nil {
			return fmt.Sprintf("Long-running transaction open for %ds", *p.MaxTrxAgeSec)
		}
		return top.Title
	case model.ForensicsRCADeadlockBurst:
		if p.DeadlockDelta != nil {
			return fmt.Sprintf("Deadlock burst detected (%d new deadlocks)", *p.DeadlockDelta)
		}
		return top.Title
	case model.ForensicsRCAPGXIDOrSlotPressure:
		return top.Title
	case model.ForensicsRCACorrelatedRecentChange:
		if len(p.CorrelatedChanges) > 0 {
			return fmt.Sprintf("Correlated recent %s %s (%s)", p.CorrelatedChanges[0].Kind, p.CorrelatedChanges[0].Key, p.CorrelatedChanges[0].Status)
		}
		return top.Title
	case model.ForensicsRCAConnectionSaturation:
		if p.ActiveSessions != nil {
			return fmt.Sprintf("Connection saturation (%d active sessions)", *p.ActiveSessions)
		}
		return top.Title
	default:
		return model.CleanAlertText(top.Summary, 256, false)
	}
}

func topWriteSurge(t *model.ForensicsWriteStormTable) *float64 {
	if t == nil {
		return nil
	}
	return t.SurgeRatio
}

func derefFloat64(p *float64) (float64, bool) {
	if p == nil {
		return 0, false
	}
	return *p, true
}
