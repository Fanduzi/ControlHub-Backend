package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
)

// DBHealthDigestStore aggregates persisted database health snapshots, slow
// queries, open DB incidents, and pending approval counts within the caller's
// or scheduled job's AccessScope, and enqueues db.health_digest outbox events.
type DBHealthDigestStore interface {
	AggregateDigest(ctx context.Context, lookbackHours, topLimit int, excludeProduction, includeSlowQueries bool, now time.Time) (model.DBHealthDigestSummary, error)
}

// DBHealthDigestRunSummary is the sanitized counts-only summary persisted into
// ops_scheduled_job_runs.summary_json after one db_health_digest run.
type DBHealthDigestRunSummary struct {
	TotalTargets               int  `json:"totalTargets"`
	HealthyCount               int  `json:"healthyCount"`
	WarningCount               int  `json:"warningCount"`
	CriticalCount              int  `json:"criticalCount"`
	UnreachableCount           int  `json:"unreachableCount"`
	TopDegradedCount           int  `json:"topDegradedCount"`
	TopSlowQueryCount          int  `json:"topSlowQueryCount"`
	OpenIncidentsCount         int  `json:"openIncidentsCount"`
	PendingChanges             int  `json:"pendingChanges"`
	PendingDataExports         int  `json:"pendingDataExports"`
	PendingQueryAccessRequests int  `json:"pendingQueryAccessRequests"`
	PendingDisclosureReveals   int  `json:"pendingDisclosureReveals"`
	OutboxEnqueued             bool `json:"outboxEnqueued"`
}

// DBHealthDigestService builds read-only daily database health digests for both
// on-demand operator preview (GET /ops/db-health-digest/preview) and built-in
// HA scheduled jobs (db_health_digest -> ops_event_outbox -> WebhookDispatcher).
type DBHealthDigestService struct {
	store DBHealthDigestStore
	clock Clock
}

// NewDBHealthDigestService constructs a DBHealthDigestService.
func NewDBHealthDigestService(store DBHealthDigestStore, clock Clock) *DBHealthDigestService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &DBHealthDigestService{
		store: store,
		clock: clock,
	}
}

// Preview builds a live read-only database health digest scoped strictly by the
// authenticated human operator's AccessScope (and production MFA policy).
func (s *DBHealthDigestService) Preview(
	ctx context.Context,
	actor AuthenticatedUser,
	lookbackHours int,
) (model.DBHealthDigestSummary, error) {
	if actor.ID == 0 {
		return model.DBHealthDigestSummary{}, ErrQueryCredentialForbidden
	}
	if lookbackHours == 0 {
		lookbackHours = model.DefaultDBHealthDigestLookbackHours
	}
	if lookbackHours < model.MinDBHealthDigestLookbackHours || lookbackHours > model.MaxDBHealthDigestLookbackHours {
		return model.DBHealthDigestSummary{}, fmt.Errorf("%w: lookbackHours must be between %d and %d",
			ErrValidationFailed, model.MinDBHealthDigestLookbackHours, model.MaxDBHealthDigestLookbackHours)
	}
	excludeProd := false
	if state, ok := ActorMFAStateFromContext(ctx); ok && state.RequireForProductionAccess && !state.Enrolled {
		excludeProd = true
	}
	includeSlowQueries := canViewWholeInstanceSessionDetail(actor)

	now := s.clock.Now().UTC()
	summary, err := s.store.AggregateDigest(ctx, lookbackHours, model.DefaultDBHealthDigestTopLimit, excludeProd, includeSlowQueries, now)
	if err != nil {
		return model.DBHealthDigestSummary{}, err
	}
	if !includeSlowQueries {
		summary.TopSlowQueries = []model.DBHealthDigestSlowQuery{}
	}
	normalizeDigestSummary(&summary, now, lookbackHours)
	summary.MarkdownPreview = BuildDBHealthDigestMarkdown(summary)
	return summary, nil
}

// RunDigestForJob executes one scheduled db_health_digest run inside the job's
// immutable AccessScope and returns both the sanitized run summary and the
// db.health_digest outbox event payload to be committed atomically inside
// CompleteJobRunWithFence so a fenced-out or crashed replica never emits an
// orphan or duplicate outbox row.
func (s *DBHealthDigestService) RunDigestForJob(
	ctx context.Context,
	job model.ScheduledJob,
	cfg model.DBHealthDigestJobConfig,
) (DBHealthDigestRunSummary, *ScheduledJobOutboxEvent, error) {
	if cfg.LookbackHours < model.MinDBHealthDigestLookbackHours || cfg.LookbackHours > model.MaxDBHealthDigestLookbackHours {
		cfg.LookbackHours = model.DefaultDBHealthDigestLookbackHours
	}
	if cfg.TopLimit < model.MinDBHealthDigestTopLimit || cfg.TopLimit > model.MaxDBHealthDigestTopLimit {
		cfg.TopLimit = model.DefaultDBHealthDigestTopLimit
	}

	now := s.clock.Now().UTC()
	summary, err := s.store.AggregateDigest(ctx, cfg.LookbackHours, cfg.TopLimit, false, true, now)
	if err != nil {
		return DBHealthDigestRunSummary{}, nil, err
	}
	normalizeDigestSummary(&summary, now, cfg.LookbackHours)
	summary.MarkdownPreview = BuildDBHealthDigestMarkdown(summary)

	payloadJSON, err := outbox.MarshalSanitizedDBHealthDigestPayload(outbox.DBHealthDigestPayloadInput{
		JobID:   job.ID,
		JobName: job.Name,
		Summary: summary,
	})
	if err != nil {
		return DBHealthDigestRunSummary{}, nil, err
	}
	outboxEv := &ScheduledJobOutboxEvent{
		AggregateType: "db_health_digest",
		EventType:     model.WebhookEventDBHealthDigest,
		AggregateID:   job.ID,
		EventVersion:  1,
		OwningTeamID:  job.OwningTeamID,
		PayloadJSON:   payloadJSON,
	}

	return DBHealthDigestRunSummary{
		TotalTargets:               summary.FleetHealth.TotalTargets,
		HealthyCount:               summary.FleetHealth.HealthyCount,
		WarningCount:               summary.FleetHealth.WarningCount,
		CriticalCount:              summary.FleetHealth.CriticalCount,
		UnreachableCount:           summary.FleetHealth.UnreachableCount,
		TopDegradedCount:           len(summary.TopDegradedTargets),
		TopSlowQueryCount:          len(summary.TopSlowQueries),
		OpenIncidentsCount:         summary.OpenIncidentsCount,
		PendingChanges:             summary.PendingApprovals.PendingChanges,
		PendingDataExports:         summary.PendingApprovals.PendingDataExports,
		PendingQueryAccessRequests: summary.PendingApprovals.PendingQueryAccessRequests,
		PendingDisclosureReveals:   summary.PendingApprovals.PendingDisclosureReveals,
		OutboxEnqueued:             true,
	}, outboxEv, nil
}

func normalizeDigestSummary(summary *model.DBHealthDigestSummary, now time.Time, lookbackHours int) {
	if summary.GeneratedAt.IsZero() {
		summary.GeneratedAt = now.UTC()
	}
	summary.LookbackHours = lookbackHours
	if summary.TopDegradedTargets == nil {
		summary.TopDegradedTargets = []model.DBHealthDigestDegradedTarget{}
	}
	if summary.TopSlowQueries == nil {
		summary.TopSlowQueries = []model.DBHealthDigestSlowQuery{}
	}
	summary.PendingApprovals.TotalPending = summary.PendingApprovals.PendingChanges +
		summary.PendingApprovals.PendingDataExports +
		summary.PendingApprovals.PendingQueryAccessRequests
}

// BuildDBHealthDigestMarkdown renders a concise, readable Markdown report
// suitable for Console preview copy and Slack/Feishu/DingTalk/WeCom delivery.
func BuildDBHealthDigestMarkdown(s model.DBHealthDigestSummary) string {
	var lines []string
	lines = append(lines,
		"### ControlHub Daily Database Health Digest",
		"",
		fmt.Sprintf("- **Generated At:** %s (last %dh)", s.GeneratedAt.UTC().Format(time.RFC3339), s.LookbackHours),
		fmt.Sprintf("- **Fleet Health:** %d healthy / %d warning / %d critical / %d unreachable (total %d)",
			s.FleetHealth.HealthyCount, s.FleetHealth.WarningCount, s.FleetHealth.CriticalCount, s.FleetHealth.UnreachableCount, s.FleetHealth.TotalTargets),
		fmt.Sprintf("- **Open DB Incidents:** %d", s.OpenIncidentsCount),
		fmt.Sprintf("- **Pending Approvals (%d total):** %d changes · %d data exports · %d query access (%d reveal)",
			s.PendingApprovals.TotalPending,
			s.PendingApprovals.PendingChanges,
			s.PendingApprovals.PendingDataExports,
			s.PendingApprovals.PendingQueryAccessRequests,
			s.PendingApprovals.PendingDisclosureReveals,
		),
	)

	if len(s.TopDegradedTargets) > 0 {
		lines = append(lines, "", "#### Top Degraded Targets")
		for _, t := range s.TopDegradedTargets {
			var metrics []string
			if t.ReplicationLagMs != nil {
				metrics = append(metrics, fmt.Sprintf("lag=%dms", *t.ReplicationLagMs))
			}
			if t.BlockedSessions != nil && *t.BlockedSessions > 0 {
				metrics = append(metrics, fmt.Sprintf("blocked=%d", *t.BlockedSessions))
			}
			if t.MaxLockWaitMs != nil && *t.MaxLockWaitMs > 0 {
				metrics = append(metrics, fmt.Sprintf("lockWait=%dms", *t.MaxLockWaitMs))
			}
			if t.PGXIDFreezePct != nil {
				metrics = append(metrics, fmt.Sprintf("xid=%.2f%%", *t.PGXIDFreezePct))
			}
			if t.DeadlockDelta != nil && *t.DeadlockDelta > 0 {
				metrics = append(metrics, fmt.Sprintf("deadlocks=+%d", *t.DeadlockDelta))
			}
			label := t.DisplayName
			if label == "" {
				label = fmt.Sprintf("resource#%d", t.ResourceID)
			}
			line := fmt.Sprintf("- **%s** (`%s`, `%s`)", label, t.Engine, t.Status)
			if len(metrics) > 0 {
				line += " — " + strings.Join(metrics, ", ")
			}
			lines = append(lines, line)
		}
	}

	if len(s.TopSlowQueries) > 0 {
		lines = append(lines, "", "#### Top Slow Query Fingerprints")
		for _, sq := range s.TopSlowQueries {
			label := sq.DisplayName
			if label == "" {
				label = fmt.Sprintf("resource#%d", sq.ResourceID)
			}
			shortDigest := sq.Digest
			if len(shortDigest) > 12 {
				shortDigest = shortDigest[:12]
			}
			line := fmt.Sprintf("- **%s** (`%s`, `%s`) — cumulative=%.1fms, avg=%.1fms, calls=%d",
				label, sq.Engine, shortDigest, sq.TotalLatencyMs, sq.AvgLatencyMs, sq.CountStar)
			if sq.DeltaLatencyMs != nil {
				line += fmt.Sprintf(", windowDelta=+%.1fms", *sq.DeltaLatencyMs)
			} else {
				line += ", baselineOnly=true"
			}
			if sq.DigestPreview != "" {
				line += fmt.Sprintf("\n  `%s`", strings.ReplaceAll(sq.DigestPreview, "`", "'"))
			}
			lines = append(lines, line)
		}
	}

	return strings.Join(lines, "\n")
}
