package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/service"
)

const maxIngestAlertTxRetries = 3

// IngestAlertTx atomically persists one alert under READ COMMITTED with retry
// on MySQL deadlock (1213) and concurrent partial-unique races (1062).
func (r *AlertIntegrationRepository) IngestAlertTx(ctx context.Context, in service.IngestAlertTxInput) (service.IngestAlertTxOutcome, error) {
	labelsRaw, err := json.Marshal(in.Alert.Labels)
	if err != nil {
		return service.IngestAlertTxOutcome{}, fmt.Errorf("marshal alert labels: %w", err)
	}
	for attempt := 0; attempt < maxIngestAlertTxRetries; attempt++ {
		outcome, retry, txErr := r.ingestAlertTxOnce(ctx, in, string(labelsRaw))
		if txErr != nil {
			if retry && attempt < maxIngestAlertTxRetries-1 {
				continue
			}
			return service.IngestAlertTxOutcome{}, txErr
		}
		return outcome, nil
	}
	return service.IngestAlertTxOutcome{}, errors.New("alert ingest transaction retry budget exhausted")
}

func (r *AlertIntegrationRepository) ingestAlertTxOnce(ctx context.Context, in service.IngestAlertTxInput, labelsJSON string) (service.IngestAlertTxOutcome, bool, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return service.IngestAlertTxOutcome{}, false, fmt.Errorf("begin ingest alert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := in.Now.UTC().Truncate(time.Microsecond)
	var outcome service.IngestAlertTxOutcome

	switch {
	case in.Alert.Status == model.AlertStatusResolved:
		outcome, err = ingestResolvedAlertTx(ctx, tx, in, labelsJSON, nowUTC)
	case in.SuppressedByID != nil:
		outcome, err = ingestSuppressedAlertTx(ctx, tx, in, labelsJSON, nowUTC)
	default:
		outcome, err = ingestFiringAlertTx(ctx, tx, in, labelsJSON, nowUTC)
	}
	if err != nil {
		return service.IngestAlertTxOutcome{}, isRetryableIngestMySQLError(err), err
	}

	if _, err := tx.ExecContext(ctx, `update alert_integrations set last_ingested_at = ? where id = ?`, nowUTC, in.IntegrationID); err != nil {
		return service.IngestAlertTxOutcome{}, isRetryableIngestMySQLError(err), fmt.Errorf("update last_ingested_at: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return service.IngestAlertTxOutcome{}, isRetryableIngestMySQLError(err), fmt.Errorf("commit ingest alert tx: %w", err)
	}
	return outcome, false, nil
}

func ingestSuppressedAlertTx(ctx context.Context, tx *sql.Tx, in service.IngestAlertTxInput, labelsJSON string, now time.Time) (service.IngestAlertTxOutcome, error) {
	// Deduplicate repeated firing alerts suppressed under the same active silence
	// via partial-unique uk_alerts_integration_suppressed (integration_id, suppressed_key).
	_, err := tx.ExecContext(ctx, `
		insert into alerts (
			integration_id, fingerprint_sha256, rule_key, provider, status, severity,
			title, summary, labels_json, generator_url, runbook_url,
			resource_id, scope_environment_id, scope_owner_id, owning_team_id,
			incident_id, suppression_kind, suppressed_by_id,
			fired_count, first_seen_at, last_seen_at, resolved_at
		) values (?, ?, ?, ?, 'suppressed', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, null, ?, ?, 1, ?, ?, null)
		on duplicate key update
			severity = values(severity),
			title = values(title),
			summary = values(summary),
			labels_json = values(labels_json),
			generator_url = values(generator_url),
			runbook_url = values(runbook_url),
			fired_count = fired_count + 1,
			last_seen_at = values(last_seen_at)
	`, in.IntegrationID, in.Alert.FingerprintSHA256[:], nullableBytes(in.Alert.RuleKey), in.Provider,
		in.Alert.Severity, in.Alert.Title, in.Alert.Summary, labelsJSON,
		nullableStringPtr(in.Alert.GeneratorURL), nullableStringPtr(in.Alert.RunbookURL),
		nullableUint64Ptr(in.Correlation.ResourceID), nullableUint64Ptr(in.Correlation.ScopeEnvironmentID),
		nullableUint64Ptr(in.Correlation.ScopeOwnerID), nullableUint64Ptr(in.Correlation.OwningTeamID),
		in.SuppressionKind, *in.SuppressedByID, now, now)
	if err != nil {
		return service.IngestAlertTxOutcome{}, fmt.Errorf("upsert suppressed alert: %w", err)
	}
	return service.IngestAlertTxOutcome{Suppressed: true}, nil
}

func ingestFiringAlertTx(ctx context.Context, tx *sql.Tx, in service.IngestAlertTxInput, labelsJSON string, now time.Time) (service.IngestAlertTxOutcome, error) {
	var outcome service.IngestAlertTxOutcome
	groupKey := in.GroupKeySHA256
	title := in.Alert.Title
	webhookTitle := in.WebhookTitle
	isStorm := false

	// 1. Check for existing open incident for (integration_id, groupKey) via partial-unique open_group_key.
	var (
		incidentID       uint64
		incidentKey      string
		existingSeverity string
		existingStatus   string
		existingVersion  uint64
		existingTeamID   sql.Null[uint64]
		existingResID    sql.Null[uint64]
	)
	err := tx.QueryRowContext(ctx, `
		select id, incident_key, severity, status, version, owning_team_id, resource_id
		from incidents
		where integration_id = ? and open_group_key = ?
		for update
	`, in.IntegrationID, groupKey[:]).Scan(&incidentID, &incidentKey, &existingSeverity, &existingStatus, &existingVersion, &existingTeamID, &existingResID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return outcome, fmt.Errorf("lookup open incident: %w", err)
	}

	createdNewIncident := errors.Is(err, sql.ErrNoRows)
	if createdNewIncident {
		// [W1-P0-6]: Per-integration incident creation cap (20/min) checked inside TX.
		var recentCount int
		if err := tx.QueryRowContext(ctx, `
			select count(*) from incidents
			where integration_id = ? and created_at >= date_sub(now(6), interval 1 minute)
		`, in.IntegrationID).Scan(&recentCount); err != nil {
			return outcome, fmt.Errorf("check incident creation rate cap: %w", err)
		}
		if recentCount >= model.MaxNewIncidentsPerMinPerIntegration {
			isStorm = true
			outcome.StormCapped = true
			groupKey = in.StormGroupSHA256
			title = "Alert storm overflow"
			webhookTitle = "Alert storm overflow"

			err = tx.QueryRowContext(ctx, `
				select id, incident_key, severity, status, version, owning_team_id, resource_id
				from incidents
				where integration_id = ? and open_group_key = ?
				for update
			`, in.IntegrationID, groupKey[:]).Scan(&incidentID, &incidentKey, &existingSeverity, &existingStatus, &existingVersion, &existingTeamID, &existingResID)
			if err == nil {
				createdNewIncident = false
			} else if !errors.Is(err, sql.ErrNoRows) {
				return outcome, fmt.Errorf("lookup storm incident: %w", err)
			}
		}
	}

	incResourceID := in.Correlation.ResourceID
	incResourceDisplayName := in.Correlation.ResourceDisplayName
	if isStorm {
		incResourceID = nil
		incResourceDisplayName = ""
	}
	if createdNewIncident {
		tmpKey := newTempIncidentKey()
		incSummary := in.Alert.Summary
		if isStorm {
			incSummary = "Alert storm rate cap reached; overflow alerts grouped by scope"
		}
		res, insErr := tx.ExecContext(ctx, `
			insert into incidents (
				incident_key, integration_id, title, summary, severity, status, source,
				group_key_sha256, rule_key, resource_id, scope_environment_id, scope_owner_id,
				owning_team_id, correlation_snapshot_version, triggered_at, version, created_at, updated_at
			) values (?, ?, ?, ?, ?, 'triggered', 'alert', ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
		`, tmpKey, in.IntegrationID, title, incSummary, in.IncidentSeverity,
			groupKey[:], nullableBytes(in.Alert.RuleKey),
			nullableUint64Ptr(incResourceID), nullableUint64Ptr(in.Correlation.ScopeEnvironmentID),
			nullableUint64Ptr(in.Correlation.ScopeOwnerID), nullableUint64Ptr(in.Correlation.OwningTeamID),
			in.Correlation.CorrelationSnapshotVersion, now, now, now)
		if insErr != nil {
			return outcome, fmt.Errorf("insert alert incident: %w", insErr)
		}
		id64, idErr := res.LastInsertId()
		if idErr != nil {
			return outcome, idErr
		}
		incidentID = uint64(id64)
		incidentKey = formatIncidentKey(incidentID)
		if _, updErr := tx.ExecContext(ctx, `update incidents set incident_key = ? where id = ?`, incidentKey, incidentID); updErr != nil {
			return outcome, fmt.Errorf("assign incident key: %w", updErr)
		}
		// Attach owning team's active default escalation policy in the same tx ([W2-P0-5]).
		if escErr := attachDefaultEscalationPolicyTx(ctx, tx, incidentID, in.Correlation.OwningTeamID); escErr != nil {
			return outcome, escErr
		}
		outcome.IncidentCreated = true
	} else {
		outcome.IncidentUpdated = true
	}
	outcome.IncidentKey = incidentKey
	outcome.IncidentID = incidentID

	// 2. Upsert active firing alert atomically via partial-unique (integration_id, active_key).
	var existingAlertID uint64
	var existingAlertIncID sql.Null[uint64]
	alertLookupErr := tx.QueryRowContext(ctx, `
		select id, incident_id
		from alerts
		where integration_id = ? and active_key = ?
		for update
	`, in.IntegrationID, in.Alert.FingerprintSHA256[:]).Scan(&existingAlertID, &existingAlertIncID)

	var alertID uint64
	newlyAttached := false
	if errors.Is(alertLookupErr, sql.ErrNoRows) {
		res, insErr := tx.ExecContext(ctx, `
			insert into alerts (
				integration_id, fingerprint_sha256, rule_key, provider, status, severity,
				title, summary, labels_json, generator_url, runbook_url,
				resource_id, scope_environment_id, scope_owner_id, owning_team_id,
				incident_id, fired_count, first_seen_at, last_seen_at, resolved_at
			) values (?, ?, ?, ?, 'firing', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, null)
		`, in.IntegrationID, in.Alert.FingerprintSHA256[:], nullableBytes(in.Alert.RuleKey), in.Provider,
			in.Alert.Severity, in.Alert.Title, in.Alert.Summary, labelsJSON,
			nullableStringPtr(in.Alert.GeneratorURL), nullableStringPtr(in.Alert.RunbookURL),
			nullableUint64Ptr(in.Correlation.ResourceID), nullableUint64Ptr(in.Correlation.ScopeEnvironmentID),
			nullableUint64Ptr(in.Correlation.ScopeOwnerID), nullableUint64Ptr(in.Correlation.OwningTeamID),
			incidentID, now, now)
		if insErr != nil {
			return outcome, fmt.Errorf("insert firing alert: %w", insErr)
		}
		id64, _ := res.LastInsertId()
		alertID = uint64(id64)
		newlyAttached = true
	} else if alertLookupErr == nil {
		alertID = existingAlertID
		if !existingAlertIncID.Valid || existingAlertIncID.V != incidentID {
			newlyAttached = true
		}
		if _, updErr := tx.ExecContext(ctx, `
			update alerts
			set severity = ?, title = ?, summary = ?, labels_json = ?,
			    generator_url = ?, runbook_url = ?, incident_id = ?,
			    fired_count = fired_count + 1, last_seen_at = ?
			where id = ?
		`, in.Alert.Severity, in.Alert.Title, in.Alert.Summary, labelsJSON,
			nullableStringPtr(in.Alert.GeneratorURL), nullableStringPtr(in.Alert.RunbookURL),
			incidentID, now, alertID); updErr != nil {
			return outcome, fmt.Errorf("update active alert: %w", updErr)
		}
	} else {
		return outcome, fmt.Errorf("lock active alert: %w", alertLookupErr)
	}
	outcome.AlertID = alertID

	metaJSON, _ := json.Marshal(map[string]any{
		"alertId":  alertID,
		"provider": in.Provider,
		"severity": in.Alert.Severity,
	})

	// 3. Timeline + outbox enqueue strictly on incident creation/state change (NEVER per alert re-fire).
	if createdNewIncident {
		evType := model.IncidentTimelineTriggered
		msg := model.CleanAlertText("Incident triggered by "+in.Provider+" alert: "+title, model.MaxIncidentNoteRunes, false)
		if isStorm {
			evType = model.IncidentTimelineStormOverflow
			msg = "Alert storm rate cap reached; overflow alerts grouped into storm incident"
		}
		if err := insertIncidentTimelineTx(ctx, tx, incidentID, evType, nil, msg, string(metaJSON), now); err != nil {
			return outcome, err
		}
		payloadJSON, payloadErr := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
			EventType:           model.WebhookEventIncidentTriggered,
			OccurredAt:          now,
			IncidentID:          incidentID,
			IncidentKey:         incidentKey,
			Title:               webhookTitle,
			Priority:            in.IncidentSeverity,
			State:               model.IncidentStatusTriggered,
			StateVersion:        1,
			TeamSlug:            in.Correlation.OwningTeamSlug,
			EnvironmentSlug:     in.Correlation.EnvironmentSlug,
			ResourceID:          incResourceID,
			ResourceDisplayName: incResourceDisplayName,
		})
		if payloadErr != nil {
			return outcome, payloadErr
		}
		dedupeKey := fmt.Sprintf("incident:%d:triggered:v1", incidentID)
		if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentTriggered, incidentID, 1, dedupeKey, in.Correlation.OwningTeamID, payloadJSON); err != nil {
			return outcome, err
		}
	} else {
		if newlyAttached {
			evType := model.IncidentTimelineAlertAttached
			if isStorm {
				evType = model.IncidentTimelineStormOverflow
			}
			msg := model.CleanAlertText("Alert attached ("+in.Provider+"): "+in.Alert.Title, model.MaxIncidentNoteRunes, false)
			if err := insertIncidentTimelineTx(ctx, tx, incidentID, evType, nil, msg, string(metaJSON), now); err != nil {
				return outcome, err
			}
		}
		// Escalate existing open incident priority when a newly attached or updated alert has higher priority (P1 > P2 > P3 > P4).
		if model.IncidentSeverityRank(in.IncidentSeverity) < model.IncidentSeverityRank(existingSeverity) {
			outcome.IncidentEscalated = true
			nextVersion := existingVersion + 1
			if _, updErr := tx.ExecContext(ctx, `
				update incidents
				set severity = ?, version = ?, updated_at = ?
				where id = ?
			`, in.IncidentSeverity, nextVersion, now, incidentID); updErr != nil {
				return outcome, fmt.Errorf("escalate incident severity on attach: %w", updErr)
			}
			escMeta, _ := json.Marshal(map[string]any{
				"alertId":          alertID,
				"previousSeverity": existingSeverity,
				"newSeverity":      in.IncidentSeverity,
			})
			escMsg := fmt.Sprintf("Incident priority escalated from %s to %s by attached alert",
				strings.ToUpper(existingSeverity), strings.ToUpper(in.IncidentSeverity))
			if err := insertIncidentTimelineTx(ctx, tx, incidentID, model.IncidentTimelineSeverityEscalated, nil, escMsg, string(escMeta), now); err != nil {
				return outcome, err
			}
			escTitle := incidentKey
			if incResourceDisplayName != "" {
				escTitle = model.CleanAlertText(incidentKey+" on "+incResourceDisplayName, 160, false)
			}
			payloadJSON, payloadErr := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
				EventType:           model.WebhookEventIncidentEscalated,
				OccurredAt:          now,
				IncidentID:          incidentID,
				IncidentKey:         incidentKey,
				Title:               escTitle,
				Priority:            in.IncidentSeverity,
				State:               existingStatus,
				StateVersion:        nextVersion,
				TeamSlug:            in.Correlation.OwningTeamSlug,
				EnvironmentSlug:     in.Correlation.EnvironmentSlug,
				ResourceID:          nullUint64ToPtr(existingResID),
				ResourceDisplayName: incResourceDisplayName,
			})
			if payloadErr != nil {
				return outcome, payloadErr
			}
			dedupeKey := fmt.Sprintf("incident:%d:severity_escalated:v%d", incidentID, nextVersion)
			if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentEscalated, incidentID, nextVersion, dedupeKey, nullUint64ToPtr(existingTeamID), payloadJSON); err != nil {
				return outcome, err
			}
		}
	}

	return outcome, nil
}

func ingestResolvedAlertTx(ctx context.Context, tx *sql.Tx, in service.IngestAlertTxInput, labelsJSON string, now time.Time) (service.IngestAlertTxOutcome, error) {
	var outcome service.IngestAlertTxOutcome
	outcome.Resolved = true

	var (
		alertID    uint64
		incidentID sql.Null[uint64]
	)
	err := tx.QueryRowContext(ctx, `
		select id, incident_id
		from alerts
		where integration_id = ? and active_key = ?
		for update
	`, in.IntegrationID, in.Alert.FingerprintSHA256[:]).Scan(&alertID, &incidentID)
	if errors.Is(err, sql.ErrNoRows) {
		// Record historical resolved observation without creating an incident.
		_, insErr := tx.ExecContext(ctx, `
			insert into alerts (
				integration_id, fingerprint_sha256, rule_key, provider, status, severity,
				title, summary, labels_json, generator_url, runbook_url,
				resource_id, scope_environment_id, scope_owner_id, owning_team_id,
				incident_id, fired_count, first_seen_at, last_seen_at, resolved_at
			) values (?, ?, ?, ?, 'resolved', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, null, 1, ?, ?, ?)
		`, in.IntegrationID, in.Alert.FingerprintSHA256[:], nullableBytes(in.Alert.RuleKey), in.Provider,
			in.Alert.Severity, in.Alert.Title, in.Alert.Summary, labelsJSON,
			nullableStringPtr(in.Alert.GeneratorURL), nullableStringPtr(in.Alert.RunbookURL),
			nullableUint64Ptr(in.Correlation.ResourceID), nullableUint64Ptr(in.Correlation.ScopeEnvironmentID),
			nullableUint64Ptr(in.Correlation.ScopeOwnerID), nullableUint64Ptr(in.Correlation.OwningTeamID),
			now, now, now)
		return outcome, insErr
	}
	if err != nil {
		return outcome, fmt.Errorf("lock firing alert for resolve: %w", err)
	}

	// Transition alert status -> resolved (clears generated active_key to NULL).
	if _, err := tx.ExecContext(ctx, `
		update alerts
		set status = 'resolved', last_seen_at = ?, resolved_at = ?
		where id = ?
	`, now, now, alertID); err != nil {
		return outcome, fmt.Errorf("mark alert resolved: %w", err)
	}

	if !incidentID.Valid || incidentID.V == 0 {
		return outcome, nil
	}

	var (
		incKey, incStatus, incSev, incTitle string
		incVersion                          uint64
		incTeamID, incResID                 sql.Null[uint64]
		envSlug, teamSlug, resDisplayName   sql.NullString
	)
	incErr := tx.QueryRowContext(ctx, `
		select i.incident_key, i.status, i.severity, i.title, i.version, i.owning_team_id, i.resource_id,
		       e.slug, t.slug, r.display_name
		from incidents i
		left join environments e on e.id = i.scope_environment_id
		left join teams t on t.id = i.owning_team_id
		left join resources r on r.id = i.resource_id
		where i.id = ?
		for update of i
	`, incidentID.V).Scan(&incKey, &incStatus, &incSev, &incTitle, &incVersion, &incTeamID, &incResID, &envSlug, &teamSlug, &resDisplayName)
	if incErr != nil {
		return outcome, nil
	}
	outcome.IncidentKey = incKey
	if incStatus == model.IncidentStatusResolved {
		return outcome, nil
	}
	outcome.IncidentUpdated = true

	metaJSON, _ := json.Marshal(map[string]any{
		"alertId":  alertID,
		"provider": in.Provider,
	})
	msg := model.CleanAlertText("Linked alert resolved ("+in.Provider+"): "+in.Alert.Title, model.MaxIncidentNoteRunes, false)
	if err := insertIncidentTimelineTx(ctx, tx, incidentID.V, model.IncidentTimelineAlertResolved, nil, msg, string(metaJSON), now); err != nil {
		return outcome, err
	}

	// [W1-P1-2]: When ALL linked firing alerts resolve on a triggered/acknowledged
	// incident, transition to mitigated (NEVER auto-close to resolved — humans close).
	var remainingFiring int
	if err := tx.QueryRowContext(ctx, `select count(*) from alerts where incident_id = ? and status = 'firing'`, incidentID.V).Scan(&remainingFiring); err != nil {
		return outcome, err
	}
	if remainingFiring == 0 && (incStatus == model.IncidentStatusTriggered || incStatus == model.IncidentStatusAcknowledged) {
		nextVersion := incVersion + 1
		if _, err := tx.ExecContext(ctx, `
			update incidents
			set status = 'mitigated', mitigated_at = ?, version = ?, updated_at = ?
			where id = ?
		`, now, nextVersion, now, incidentID.V); err != nil {
			return outcome, fmt.Errorf("auto-mitigate incident on alert resolve: %w", err)
		}
		// Strict lock order ([W2-P0-5]): incidents row already locked FOR UPDATE above.
		if err := disableIncidentEscalationTx(ctx, tx, incidentID.V); err != nil {
			return outcome, err
		}
		if err := insertIncidentTimelineTx(ctx, tx, incidentID.V, model.IncidentTimelineMitigated, nil, "All linked alerts resolved; incident moved to mitigated awaiting operator closure", "", now); err != nil {
			return outcome, err
		}
		payloadJSON, payloadErr := outbox.MarshalSanitizedIncidentPayload(outbox.IncidentPayloadInput{
			EventType:           model.WebhookEventIncidentMitigated,
			OccurredAt:          now,
			IncidentID:          incidentID.V,
			IncidentKey:         incKey,
			Title:               in.WebhookTitle,
			Priority:            incSev,
			State:               model.IncidentStatusMitigated,
			StateVersion:        nextVersion,
			TeamSlug:            teamSlug.String,
			EnvironmentSlug:     envSlug.String,
			ResourceID:          nullUint64ToPtr(incResID),
			ResourceDisplayName: resDisplayName.String,
		})
		if payloadErr != nil {
			return outcome, payloadErr
		}
		dedupeKey := fmt.Sprintf("incident:%d:mitigated:v%d", incidentID.V, nextVersion)
		if err := insertOutboxEventTx(ctx, tx, model.WebhookEventIncidentMitigated, incidentID.V, nextVersion, dedupeKey, nullUint64ToPtr(incTeamID), payloadJSON); err != nil {
			return outcome, err
		}
		outcome.IncidentMitigated = true
		outcome.IncidentSeverity = incSev
	}

	return outcome, nil
}

func insertIncidentTimelineTx(ctx context.Context, tx *sql.Tx, incidentID uint64, eventType string, actorUserID *uint64, message, metadataJSON string, now time.Time) error {
	var actorArg, metaArg any
	if actorUserID != nil && *actorUserID > 0 {
		actorArg = *actorUserID
	}
	if strings.TrimSpace(metadataJSON) != "" {
		metaArg = metadataJSON
	}
	_, err := tx.ExecContext(ctx, `
		insert into incident_timeline_events (incident_id, event_type, actor_user_id, message, metadata_json, created_at)
		values (?, ?, ?, ?, ?, ?)
	`, incidentID, eventType, actorArg, message, metaArg, now.UTC().Truncate(time.Microsecond))
	if err != nil {
		return fmt.Errorf("insert incident timeline event: %w", err)
	}
	return nil
}

func isRetryableIngestMySQLError(err error) bool {
	var me *mysqldriver.MySQLError
	if !errors.As(err, &me) {
		return false
	}
	return me.Number == 1213 || me.Number == 1062
}

func newTempIncidentKey() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "TMP-" + hex.EncodeToString(b[:])
}

func formatIncidentKey(id uint64) string {
	return fmt.Sprintf("INC-%06d", id)
}

func nullableUint64Ptr(p *uint64) any {
	if p == nil || *p == 0 {
		return nil
	}
	return *p
}

func nullableStringPtr(p *string) any {
	if p == nil || strings.TrimSpace(*p) == "" {
		return nil
	}
	return *p
}

func nullableBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

var _ service.AlertIntakeRepository = (*AlertIntegrationRepository)(nil)
